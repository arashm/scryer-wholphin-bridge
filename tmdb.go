package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

func (b *bridge) acquireTMDB(ctx context.Context) error {
	select {
	case b.tmdbSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *bridge) tmdbGet(ctx context.Context, path string, out any) error {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.tmdbBaseURL+path+sep+"language=en-US", nil)
	if err != nil {
		return err
	}
	if strings.HasPrefix(b.tmdbKey, "eyJ") { // v4 tokens are JWTs
		req.Header.Set("Authorization", "Bearer "+b.tmdbKey)
	} else {
		req.URL.RawQuery += "&api_key=" + url.QueryEscape(b.tmdbKey)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the URL may hold the key, keep it out of logs and responses
		}
		return fmt.Errorf("tmdb: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return json.NewDecoder(resp.Body).Decode(out)
	case http.StatusNotFound:
		return &httpError{http.StatusNotFound, "not found on TMDB"}
	}
	return fmt.Errorf("tmdb: HTTP %d", resp.StatusCode)
}

type tmdbCredit struct {
	ID           int    `json:"id"`
	MediaType    string `json:"media_type"`
	Title        string `json:"title"`
	Name         string `json:"name"`
	Character    string `json:"character"`
	Job          string `json:"job"`
	Overview     string `json:"overview"`
	PosterPath   string `json:"poster_path"`
	BackdropPath string `json:"backdrop_path"`
	ReleaseDate  string `json:"release_date"`
	FirstAirDate string `json:"first_air_date"`
	Adult        bool   `json:"adult"`
}

func creditResults(cs []tmdbCredit) []result {
	out := []result{}
	for _, c := range cs {
		if c.Adult || (c.MediaType != "movie" && c.MediaType != "tv") {
			continue
		}
		out = append(out, result{ID: c.ID, MediaType: c.MediaType, Title: c.Title, Name: c.Name,
			Character: c.Character, Job: c.Job, Overview: c.Overview,
			PosterPath: c.PosterPath, BackdropPath: c.BackdropPath,
			ReleaseDate: c.ReleaseDate, FirstAirDate: c.FirstAirDate})
	}
	return out
}

func (b *bridge) personCredits(ctx context.Context, r *http.Request, token string) (any, error) {
	id, err := pathInt(r, "id")
	if err != nil {
		return nil, err
	}
	empty := map[string]any{"id": id, "cast": []result{}, "crew": []result{}}
	if b.tmdbKey == "" {
		if err := b.verifyAuth(ctx, token); err != nil {
			return nil, err
		}
		return empty, nil
	}
	var d struct{ Cast, Crew []tmdbCredit }
	if err := b.tmdbGet(ctx, "/person/"+strconv.Itoa(id)+"/combined_credits", &d); err != nil {
		return nil, err
	}
	cast, crew := creditResults(d.Cast), creditResults(d.Crew)
	if len(cast) == 0 && len(crew) == 0 {
		if err := b.verifyAuth(ctx, token); err != nil {
			return nil, err
		}
		return empty, nil
	}
	// Credits already come from TMDB, so skip redundant overview lookups.
	all, err := b.fillMediaInfo(ctx, token, append(cast, crew...), false) // one Scryer lookup for both
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id, "cast": all[:len(cast)], "crew": all[len(cast):]}, nil
}

var (
	tmdbSizeRe = regexp.MustCompile(`^(original|[wh][0-9]+|w[0-9]+_and_h[0-9]+_(multi_faces|bestv2|face))$`)
	tmdbFileRe = regexp.MustCompile(`^[A-Za-z0-9_-]+\.(jpg|png|svg)$`)
)

// tmdbImage redirects TMDB image paths (from person credits) to TMDB's image CDN.
func tmdbImage(w http.ResponseWriter, r *http.Request) {
	size, file := r.PathValue("size"), r.PathValue("file")
	if !tmdbSizeRe.MatchString(size) || !tmdbFileRe.MatchString(file) {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, "https://image.tmdb.org/t/p/"+size+"/"+file, http.StatusFound)
}

// tmdbBasics is a title's TMDB overview and backdrop file. Scryer's discovery items lack the
// overview and often the backdrop; one request gets both, remembered for a week.
type tmdbBasics struct{ Overview, Backdrop string }

func sanitizeTMDBBackdrop(p string) string {
	if tmdbFileRe.MatchString(strings.TrimPrefix(p, "/")) {
		return p
	}
	return ""
}

func (b *bridge) tmdbTitle(ctx context.Context, kind string, id int) tmdbBasics {
	if b.tmdbKey == "" {
		return tmdbBasics{}
	}
	return cached(ctx, b.cache, "tmdb:"+kind+":"+strconv.Itoa(id), func() (tmdbBasics, bool) {
		if err := b.acquireTMDB(ctx); err != nil {
			return tmdbBasics{}, false
		}
		defer func() { <-b.tmdbSem }()
		var d struct {
			Overview     string
			BackdropPath string `json:"backdrop_path"`
		}
		err := b.tmdbGet(ctx, "/"+kind+"/"+strconv.Itoa(id), &d)
		var he *httpError
		if errors.As(err, &he) && he.code == http.StatusNotFound {
			return tmdbBasics{}, true
		}
		if err != nil {
			return tmdbBasics{}, false
		}
		return tmdbBasics{d.Overview, sanitizeTMDBBackdrop(d.BackdropPath)}, true
	})
}

// tmdbBackdrop looks up a title's backdrop file on TMDB, or "" without a key or backdrop.
func (b *bridge) tmdbBackdrop(ctx context.Context) func(kind string, id int) string {
	return func(kind string, id int) string { return b.tmdbTitle(ctx, kind, id).Backdrop }
}

// tmdbOverviews fills empty overviews, which Wholphin shows in the Discover header.
func (b *bridge) tmdbOverviews(ctx context.Context, rs []result) {
	if b.tmdbKey == "" {
		return
	}
	var wg sync.WaitGroup
	for i := range rs {
		if rs[i].Overview == "" {
			wg.Add(1)
			go func(r *result) {
				defer wg.Done()
				r.Overview = b.tmdbTitle(ctx, r.MediaType, r.ID).Overview
			}(&rs[i])
		}
	}
	wg.Wait()
}

type tmdbPerson struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Character   string `json:"character,omitempty"`
	Job         string `json:"job,omitempty"`
	Department  string `json:"department,omitempty"`
	ProfilePath string `json:"profile_path,omitempty"`
}

// seerrPerson is Seerr's CreditCast/CreditCrew; same fields as tmdbPerson, so it converts directly.
type seerrPerson struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Character   string `json:"character,omitempty"`
	Job         string `json:"job,omitempty"`
	Department  string `json:"department,omitempty"`
	ProfilePath string `json:"profilePath,omitempty"`
}

func seerrPeople(ps []tmdbPerson) []seerrPerson {
	out := make([]seerrPerson, len(ps))
	for i, p := range ps {
		out[i] = seerrPerson(p)
	}
	return out
}

// tmdbRelease is a country's entry in TMDB release_dates, which Seerr passes through as "releases".
type tmdbRelease struct {
	Country string `json:"iso_3166_1"`
	Dates   []struct {
		Certification string `json:"certification"`
	} `json:"release_dates"`
}

// tmdbContentRating is a country's entry in TMDB TV content_ratings, which Seerr passes as "contentRatings".
type tmdbContentRating struct {
	Country string `json:"iso_3166_1"`
	Rating  string `json:"rating"`
}

type tmdbExtraResult struct {
	fields   map[string]any
	overview string
}

// tmdbExtras fetches the details-page fields Scryer lacks: cast and crew, trailers, age ratings,
// tagline and episode runtime (TV). It runs alongside the Scryer query, and its result is cached
// and merged into the response. Also populates the basics cache so the subsequent backdrop request
// avoids another TMDB call. Empty without a key or on error, so the page still loads.
func (b *bridge) tmdbExtras(ctx context.Context, kind string, id int) <-chan tmdbExtraResult {
	ch := make(chan tmdbExtraResult, 1)
	if b.tmdbKey == "" {
		ch <- tmdbExtraResult{}
		return ch
	}
	key := "tmdb:extras:" + kind + ":" + strconv.Itoa(id)
	if v, ok := cachedGet[tmdbExtraResult](b.cache, key); ok {
		ch <- v
		return ch
	}
	go func() {
		ch <- cached(ctx, b.cache, key, func() (tmdbExtraResult, bool) {
			if err := b.acquireTMDB(ctx); err != nil {
				return tmdbExtraResult{}, false
			}
			defer func() { <-b.tmdbSem }()
			var d struct {
				Overview       string
				BackdropPath   string `json:"backdrop_path"`
				Tagline        string
				EpisodeRunTime []int `json:"episode_run_time"`
				LastEpisode    *struct {
					Runtime int
				} `json:"last_episode_to_air"`
				Credits struct{ Cast, Crew []tmdbPerson }
				Videos  struct {
					Results []struct{ Key, Name, Site, Type string }
				}
				ReleaseDates   struct{ Results []tmdbRelease }       `json:"release_dates"`
				ContentRatings struct{ Results []tmdbContentRating } `json:"content_ratings"`
			}
			appendTo := "credits,videos,content_ratings"
			if kind == "movie" {
				appendTo = "credits,videos,release_dates"
			}
			if err := b.tmdbGet(ctx, "/"+kind+"/"+strconv.Itoa(id)+"?append_to_response="+appendTo, &d); err != nil {
				log.Printf("tmdb %s %d: %v", kind, id, err)
				return tmdbExtraResult{}, false
			}
			b.cache.set("tmdb:"+kind+":"+strconv.Itoa(id), tmdbBasics{
				Overview: d.Overview,
				Backdrop: sanitizeTMDBBackdrop(d.BackdropPath),
			})
			videos := []map[string]string{}
			for _, v := range d.Videos.Results {
				if v.Site == "YouTube" && v.Type == "Trailer" { // Wholphin only shows trailers
					videos = append(videos, map[string]string{"key": v.Key, "name": v.Name, "site": v.Site, "type": v.Type,
						"url": "https://www.youtube.com/watch?v=" + url.QueryEscape(v.Key)})
				}
			}
			out := map[string]any{
				"tagline":       d.Tagline,
				"credits":       map[string]any{"cast": seerrPeople(d.Credits.Cast), "crew": seerrPeople(d.Credits.Crew)},
				"relatedVideos": videos,
			}
			if kind == "movie" {
				// Wholphin shows the first certification of a country, so drop the dates without one
				// (premieres, digital releases) or the rating is usually missing.
				rels := []tmdbRelease{}
				for _, r := range d.ReleaseDates.Results {
					dates := r.Dates[:0]
					for _, x := range r.Dates {
						if x.Certification != "" {
							dates = append(dates, x)
						}
					}
					if len(dates) > 0 {
						r.Dates = dates
						rels = append(rels, r)
					}
				}
				out["releases"] = map[string]any{"results": rels}
			} else {
				rt := d.EpisodeRunTime
				if len(rt) == 0 && d.LastEpisode != nil && d.LastEpisode.Runtime > 0 { // TMDB leaves it empty for most newer shows
					rt = []int{d.LastEpisode.Runtime}
				}
				if rt == nil {
					rt = []int{}
				}
				out["episodeRunTime"] = rt
				crs := []tmdbContentRating{}
				for _, r := range d.ContentRatings.Results {
					if r.Rating != "" {
						crs = append(crs, r)
					}
				}
				out["contentRatings"] = map[string]any{"results": crs}
			}
			return tmdbExtraResult{fields: out, overview: d.Overview}, true
		})
	}()
	return ch
}

// seerrToTMDB maps Seerr's discover filters to TMDB's. Any of them set makes the grid come
// from TMDB, since Scryer's discovery can't filter by them.
var seerrToTMDB = map[string]string{
	"language": "with_original_language",
	"genre":    "with_genres", "studio": "with_companies", "network": "with_networks",
	"keywords": "with_keywords", "excludeKeywords": "without_keywords",
	"primaryReleaseDateGte": "primary_release_date.gte", "primaryReleaseDateLte": "primary_release_date.lte",
	"firstAirDateGte": "first_air_date.gte", "firstAirDateLte": "first_air_date.lte",
	"withRuntimeGte": "with_runtime.gte", "withRuntimeLte": "with_runtime.lte",
	"voteAverageGte": "vote_average.gte", "voteAverageLte": "vote_average.lte",
	"voteCountGte": "vote_count.gte", "voteCountLte": "vote_count.lte",
	"watchProviders": "with_watch_providers", "status": "with_status",
	"certification": "certification", "certificationGte": "certification.gte", "certificationLte": "certification.lte",
}

// tmdbDiscover serves a filtered or re-sorted Discover grid from TMDB, with library status
// from Scryer. Unfiltered grids (and everything without a key) stay on Scryer's lists.
func (b *bridge) tmdbDiscover(kind string, scryer apiFunc) apiFunc {
	return func(ctx context.Context, r *http.Request, token string) (any, error) {
		q, v := r.URL.Query(), url.Values{}
		for s, t := range seerrToTMDB {
			if x := q.Get(s); x != "" {
				// Wholphin joins multiple watch providers with commas, which TMDB treats as AND.
				// Seerr's spec uses '|' (OR) so selecting multiple services matches any of them.
				if t == "with_watch_providers" {
					x = strings.ReplaceAll(x, ",", "|")
				}
				v.Set(t, x)
			}
		}
		sort := q.Get("sortBy")
		if b.tmdbKey == "" || (len(v) == 0 && (sort == "" || sort == "popularity.desc")) {
			return scryer(ctx, r, token)
		}
		if v.Get("vote_average.gte") != "" && v.Get("vote_count.gte") == "" {
			v.Set("vote_count.gte", "50") // or titles with a single 10/10 vote pass every rating filter
		}
		if kind == "tv" {
			sort = strings.Replace(sort, "original_title", "original_name", 1) // older Wholphin builds sent the movie key for TV
		}
		if sort != "" {
			v.Set("sort_by", sort)
			if strings.HasPrefix(sort, "vote_average") && v.Get("vote_count.gte") == "" {
				v.Set("vote_count.gte", "200") // ponytail: fixed floor, else the top is obscure 10/10s
			}
		}
		for s, t := range map[string]string{"watchRegion": "watch_region", "certificationCountry": "certification_country"} {
			if x := q.Get(s); x != "" {
				v.Set(t, x)
			}
		}
		if v.Get("with_watch_providers") != "" && !regionRe.MatchString(v.Get("watch_region")) {
			v.Set("watch_region", "US")
		}
		if (v.Get("certification") != "" || v.Get("certification.gte") != "" || v.Get("certification.lte") != "") && !regionRe.MatchString(v.Get("certification_country")) {
			v.Set("certification_country", "US")
		}
		pg := queryInt(r, "page", 1)
		v.Set("page", strconv.Itoa(pg))
		return b.tmdbPage(ctx, token, kind, "/discover/"+kind+"?"+v.Encode(), pg)
	}
}

// recommendations is TMDB's "viewers also liked" list; Similar stays on Scryer's neighbors.
// Without a key it's empty, so Wholphin hides the row instead of repeating Similar.
func (b *bridge) recommendations(kind string) apiFunc {
	return func(ctx context.Context, r *http.Request, token string) (any, error) {
		id, err := pathInt(r, "id")
		if err != nil {
			return nil, err
		}
		pg := queryInt(r, "page", 1)
		if b.tmdbKey == "" {
			if err := b.verifyAuth(ctx, token); err != nil {
				return nil, err
			}
			return page{Page: pg, Results: []result{}}, nil
		}
		return b.tmdbPage(ctx, token, kind, "/"+kind+"/"+strconv.Itoa(id)+"/recommendations?page="+strconv.Itoa(pg), pg)
	}
}

// tmdbPage turns one page of a TMDB title list into a Seerr page with library status from Scryer.
func (b *bridge) tmdbPage(ctx context.Context, token, kind, path string, pg int) (any, error) {
	var d struct {
		TotalPages   int `json:"total_pages"`
		TotalResults int `json:"total_results"`
		Results      []tmdbCredit
	}
	if err := b.tmdbGet(ctx, path, &d); err != nil {
		return nil, err
	}
	for i := range d.Results {
		if d.Results[i].MediaType == "" { // discover results don't say
			d.Results[i].MediaType = kind
		}
	}
	rs := creditResults(d.Results)
	if len(rs) == 0 {
		if err := b.verifyAuth(ctx, token); err != nil {
			return nil, err
		}
	} else {
		var err error
		// Results already come from TMDB, so skip redundant overview lookups.
		rs, err = b.fillMediaInfo(ctx, token, rs, false)
		if err != nil {
			return nil, err
		}
	}
	pages := min(d.TotalPages, 500) // TMDB serves no page past 500
	return page{Page: pg, TotalPages: pages, TotalResults: min(d.TotalResults, pages*pageSize), Results: rs}, nil
}

type genreSlide struct {
	ID        int      `json:"id"`
	Name      string   `json:"name"`
	Backdrops []string `json:"backdrops"`
}

// genreSlider lists TMDB's genres, each with backdrops of its most popular titles, for the
// Discover genre rows and the genre filter. Remembered for a week.
func (b *bridge) genreSlider(kind string) apiFunc {
	return func(ctx context.Context, r *http.Request, token string) (any, error) {
		if err := b.verifyAuth(ctx, token); err != nil {
			return nil, err
		}
		if b.tmdbKey == "" {
			return []genreSlide{}, nil
		}
		gs := cached(ctx, b.cache, "tmdb:genres:"+kind, func() ([]genreSlide, bool) {
			var d struct {
				Genres []struct {
					ID   int
					Name string
				}
			}
			if err := b.tmdbGet(ctx, "/genre/"+kind+"/list", &d); err != nil {
				log.Printf("tmdb genres %s: %v", kind, err)
				return nil, false
			}
			out := make([]genreSlide, len(d.Genres))
			var wg sync.WaitGroup
			var failed atomic.Bool
			for i, g := range d.Genres {
				out[i] = genreSlide{g.ID, g.Name, []string{}}
				wg.Add(1)
				go func(s *genreSlide) {
					defer wg.Done()
					if err := b.acquireTMDB(ctx); err != nil {
						failed.Store(true)
						return
					}
					defer func() { <-b.tmdbSem }()
					var p struct {
						Results []struct {
							BackdropPath string `json:"backdrop_path"`
						}
					}
					if err := b.tmdbGet(ctx, "/discover/"+kind+"?sort_by=popularity.desc&with_genres="+strconv.Itoa(s.ID), &p); err != nil {
						failed.Store(true) // keep what loaded, but try again next time
						return
					}
					for _, x := range p.Results {
						if len(s.Backdrops) < 4 && sanitizeTMDBBackdrop(x.BackdropPath) != "" {
							s.Backdrops = append(s.Backdrops, x.BackdropPath)
						}
					}
				}(&out[i])
			}
			wg.Wait()
			return out, !failed.Load()
		})
		if gs == nil {
			return nil, &httpError{http.StatusBadGateway, "TMDB genres unavailable"}
		}
		return gs, nil
	}
}

type watchProvider struct {
	ID              int    `json:"id"`
	Name            string `json:"name"`
	LogoPath        string `json:"logoPath,omitempty"`
	DisplayPriority int    `json:"displayPriority"`
}

var regionRe = regexp.MustCompile(`^[A-Z]{2}$`)

// watchProviders lists the streaming services of a region, for the Studios filter. Remembered for a week.
func (b *bridge) watchProviders(ctx context.Context, r *http.Request, token string) (any, error) {
	if err := b.verifyAuth(ctx, token); err != nil {
		return nil, err
	}
	kind, region := "movie", r.URL.Query().Get("watchRegion")
	if r.PathValue("kind") == "tv" {
		kind = "tv"
	}
	if !regionRe.MatchString(region) {
		region = "US"
	}
	if b.tmdbKey == "" {
		return []watchProvider{}, nil
	}
	ps := cached(ctx, b.cache, "tmdb:providers:"+kind+":"+region, func() ([]watchProvider, bool) {
		var d struct {
			Results []struct {
				ID         int            `json:"provider_id"`
				Name       string         `json:"provider_name"`
				LogoPath   string         `json:"logo_path"`
				Priorities map[string]int `json:"display_priorities"`
			}
		}
		if err := b.tmdbGet(ctx, "/watch/providers/"+kind+"?watch_region="+region, &d); err != nil {
			log.Printf("tmdb providers %s %s: %v", kind, region, err)
			return nil, false
		}
		out := make([]watchProvider, len(d.Results))
		for i, x := range d.Results {
			out[i] = watchProvider{x.ID, x.Name, x.LogoPath, x.Priorities[region]}
		}
		// Wholphin lists them in order, so the big services come first.
		slices.SortStableFunc(out, func(a, b watchProvider) int { return a.DisplayPriority - b.DisplayPriority })
		return out, true
	})
	if ps == nil {
		return nil, &httpError{http.StatusBadGateway, "TMDB watch providers unavailable"}
	}
	return ps, nil
}

// tmdbSearch answers the search box from TMDB's multi search when there is a key. Scryer's
// search returns up to 20 movies before any series, in no order of popularity, and no people:
// "breaking bad" put El Camino and five fan shorts above the series, and "brad pitt" gave
// documentaries about him. TMDB ranks movies, series and people together by popularity, so
// the title or actor meant comes first, and a person opens their filmography in Wholphin.
func (b *bridge) tmdbSearch(ctx context.Context, token, q string, pg int) (any, error) {
	var d struct {
		TotalPages   int `json:"total_pages"`
		TotalResults int `json:"total_results"`
		Results      []struct {
			tmdbCredit
			ProfilePath string       `json:"profile_path"`
			Department  string       `json:"known_for_department"`
			KnownFor    []tmdbCredit `json:"known_for"`
		}
	}
	v := url.Values{"query": {q}, "page": {strconv.Itoa(pg)}, "include_adult": {"false"}}
	if err := b.tmdbGet(ctx, "/search/multi?"+v.Encode(), &d); err != nil {
		return nil, err
	}
	rs, titles, at := []result{}, []tmdbCredit{}, []int{}
	for _, x := range d.Results {
		switch x.MediaType {
		case "movie", "tv":
			if x.Adult {
				continue
			}
			at = append(at, len(rs))
			titles = append(titles, x.tmdbCredit)
			rs = append(rs, result{})
		case "person":
			if x.Adult || (x.ProfilePath == "" && len(x.KnownFor) == 0) {
				continue // nameless extras with no picture and no credits only bury the real hits
			}
			rs = append(rs, personResult(x.ID, x.Name, x.ProfilePath, x.Department, x.KnownFor))
		}
	}
	if len(titles) == 0 {
		if err := b.verifyAuth(ctx, token); err != nil {
			return nil, err
		}
	} else {
		// Results already come from TMDB, so skip redundant overview lookups.
		filled, err := b.fillMediaInfo(ctx, token, creditResults(titles), false)
		if err != nil {
			return nil, err
		}
		for i, r := range filled { // adult entries were filtered above, so indexes line up
			rs[at[i]] = r
		}
	}
	pages := min(d.TotalPages, 500)
	return page{Page: pg, TotalPages: pages, TotalResults: min(d.TotalResults, pages*pageSize), Results: rs}, nil
}

// personResult is a person as a search card. Wholphin draws every search card from posterPath
// and its text from overview, so the face goes in both image fields and "known for" in the overview.
func personResult(id int, name, profile, dept string, known []tmdbCredit) result {
	names := []string{}
	for _, k := range known {
		if t := cmp.Or(k.Title, k.Name); t != "" {
			names = append(names, t)
		}
	}
	overview := dept
	if len(names) > 0 {
		overview = strings.TrimSpace(dept + ": " + strings.Join(names, ", "))
		overview = strings.TrimPrefix(overview, ": ")
	}
	return result{ID: id, MediaType: "person", Name: name, Overview: overview, PosterPath: profile, ProfilePath: profile}
}
