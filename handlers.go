package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	pageSize        = 20
	maxRequestLimit = 1000
	maxBodyBytes    = 64 << 10
)

type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return e.msg }

// withStatus lets a handler return something other than 200.
type withStatus struct {
	code int
	v    any
}

type apiFunc func(ctx context.Context, r *http.Request, token string) (any, error)

// api wraps a handler: requires the Scryer API key (Wholphin sends it as X-Api-Key),
// caps request body size, and maps errors to HTTP statuses.
func (b *bridge) api(f apiFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("X-Api-Key")
		if token == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "missing X-Api-Key"})
			return
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		}
		v, err := f(r.Context(), r, token)
		if err != nil {
			code := http.StatusBadGateway
			var he *httpError
			var se *scryerError
			switch {
			case errors.As(err, &he):
				code = he.code
			case errors.As(err, &se):
				code = se.status()
			}
			log.Printf("%s %s: %d %v", r.Method, r.URL.Path, code, err)
			writeJSON(w, code, map[string]string{"message": err.Error()})
			return
		}
		if s, ok := v.(withStatus); ok {
			if s.v == nil {
				w.WriteHeader(s.code)
				return
			}
			writeJSON(w, s.code, s.v)
			return
		}
		writeJSON(w, http.StatusOK, v)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func pathInt(r *http.Request, name string) (int, error) {
	n, err := strconv.Atoi(r.PathValue(name))
	if err != nil || n <= 0 {
		return 0, &httpError{http.StatusBadRequest, "invalid " + name}
	}
	return n, nil
}

func queryInt(r *http.Request, name string, def int) int {
	if n, err := strconv.Atoi(r.URL.Query().Get(name)); err == nil && n > 0 {
		return n
	}
	return def
}

// cleanSeasons drops non-positive and duplicate season numbers, keeping sorted order.
func cleanSeasons(xs []int) []int {
	seen := map[int]bool{}
	out := make([]int, 0, len(xs))
	for _, n := range xs {
		if n > 0 && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// ---- auth / settings ----

func (b *bridge) verifyAuth(ctx context.Context, token string) error {
	var d struct{ Me *struct{ ID string } }
	if err := b.gql(ctx, token, `{ me{id} }`, nil, &d); err != nil {
		return err
	}
	if d.Me == nil {
		return &httpError{http.StatusUnauthorized, "invalid Scryer API key"}
	}
	return nil
}

func (b *bridge) authMe(ctx context.Context, r *http.Request, token string) (any, error) {
	var d struct {
		Me *struct{ ID, Username string }
		R  []struct{ Facet string }
		A  []struct{ Facet string }
	}
	err := b.gql(ctx, token, `{ me{id username} r: libraries(permission:REQUEST){facet} a: libraries(permission:AUTO_APPROVE_REQUESTS){facet} }`, nil, &d)
	if err != nil {
		return nil, err
	}
	if d.Me == nil {
		return nil, &httpError{http.StatusUnauthorized, "invalid Scryer API key"}
	}
	facets := func(xs []struct{ Facet string }) (out []string) {
		for _, x := range xs {
			out = append(out, x.Facet)
		}
		return
	}
	return seerrUser{
		ID: hashID(d.Me.ID), Username: d.Me.Username, DisplayName: d.Me.Username,
		Permissions: permissions(facets(d.R), facets(d.A)),
	}, nil
}

func settingsPublic(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{
		"initialized":           true,
		"cacheImages":           true,
		"movie4kEnabled":        false,
		"series4kEnabled":       false,
		"enableSpecialEpisodes": false,
	})
}

// ---- library lookup shared by every list ----

// lookup fetches library titles + the user's active (PENDING/APPROVED) requests for a set of tmdb ids in one call.
func (b *bridge) lookup(ctx context.Context, token string, ids []int) (*library, error) {
	seen := make(map[int]bool, len(ids))
	vals := make([]string, 0, len(ids))
	for _, id := range ids {
		if id > 0 && !seen[id] {
			seen[id] = true
			vals = append(vals, strconv.Itoa(id))
		}
	}
	var d struct {
		Me *struct{ ID string }
		T  []title
		QP []scryerRequest
		QA []scryerRequest
	}
	q := `query($ids:[String!]!){ me{id} t: titlesByExternalIds(source:"tmdb", values:$ids){` + titleFields + `} qp: myMediaRequests(status:PENDING, limit:1000){` + requestFields + `} qa: myMediaRequests(status:APPROVED, limit:1000){` + requestFields + `} }`
	if err := b.gql(ctx, token, q, map[string]any{"ids": vals}, &d); err != nil {
		return nil, err
	}
	if d.Me == nil {
		return nil, &httpError{http.StatusUnauthorized, "invalid Scryer API key"}
	}
	return newLibrary(d.T, append(d.QP, d.QA...), hashID(d.Me.ID)), nil
}

// fillMediaInfo attaches Scryer library/request status to rs. When fillOverviews is true
// (for Scryer-sourced lists that omit descriptions), missing overviews are fetched from TMDB
// in parallel with the Scryer lookup.
func (b *bridge) fillMediaInfo(ctx context.Context, token string, rs []result, fillOverviews bool) ([]result, error) {
	ids := make([]int, len(rs))
	for i, r := range rs {
		ids[i] = r.ID
	}
	if len(ids) == 0 {
		return rs, nil
	}
	var ovWG sync.WaitGroup
	ovCtx, cancelOv := context.WithCancel(ctx)
	defer cancelOv()
	if fillOverviews && b.tmdbKey != "" {
		ovWG.Add(1)
		go func() {
			defer ovWG.Done()
			b.tmdbOverviews(ovCtx, rs)
		}()
	}
	lib, err := b.lookup(ctx, token, ids)
	if err != nil {
		cancelOv()
		ovWG.Wait()
		return nil, err
	}
	ovWG.Wait()
	for i := range rs {
		rs[i].MediaInfo = lib.mediaInfo(rs[i].MediaType, rs[i].ID)
	}
	return rs, nil
}

func newResult(k string, tmdb int, name string, year *int, overview, poster, backdrop *string) result {
	r := result{ID: tmdb, MediaType: k, Overview: str(overview), PosterPath: imagePath(poster), BackdropPath: backdropPath(k, tmdb, backdrop, poster)}
	if k == "movie" {
		r.Title, r.ReleaseDate = name, yearDate(year)
	} else {
		r.Name, r.FirstAirDate = name, yearDate(year)
	}
	return r
}

func discoveryResults(items []discoveryItem) []result {
	out := []result{}
	for _, it := range items {
		k := ""
		switch it.TargetKind {
		case "movie":
			k = "movie"
		case "series", "anime":
			k = "tv"
		default:
			continue
		}
		tmdb := 0
		for _, x := range it.ExternalIDs {
			if x.Source == "tmdb" {
				tmdb, _ = strconv.Atoi(x.ID)
			}
		}
		if tmdb == 0 {
			continue // Wholphin addresses everything by tmdb id
		}
		out = append(out, newResult(k, tmdb, it.DisplayTitle, it.Year, it.Overview, it.PosterURL, it.BackgroundURL))
	}
	return out
}

const discoveryFields = `targetKind displayTitle year posterUrl backgroundUrl overview externalIds{source id}`

// ---- search / discover / similar ----

func (b *bridge) search(ctx context.Context, r *http.Request, token string) (any, error) {
	pg := queryInt(r, "page", 1)
	empty := page{Page: pg, Results: []result{}}
	q := strings.TrimSpace(r.URL.Query().Get("query"))
	if q == "" {
		return empty, nil
	}
	if b.tmdbKey != "" {
		return b.tmdbSearch(ctx, token, q, pg)
	}
	if pg > 1 { // Scryer search has no paging: everything is on page 1
		return empty, nil
	}
	var d struct {
		S struct{ Movies, Series, Anime []searchItem }
	}
	err := b.gql(ctx, token, `query($q:String!){ s: searchMetadataMulti(query:$q, limit:20, language:"en"){ movies{tmdbId name year overview posterUrl} series{tmdbId name year overview posterUrl} anime{tmdbId name year overview posterUrl} } }`, map[string]any{"q": q}, &d)
	if err != nil {
		return nil, err
	}
	rs, seen := []result{}, map[string]bool{}
	add := func(k string, items []searchItem) {
		for _, it := range items {
			if it.TmdbID == nil || seen[k+strconv.Itoa(*it.TmdbID)] {
				continue
			}
			seen[k+strconv.Itoa(*it.TmdbID)] = true
			rs = append(rs, newResult(k, *it.TmdbID, it.Name, it.Year, it.Overview, it.PosterURL, nil))
		}
	}
	add("movie", d.S.Movies)
	add("tv", d.S.Anime)
	add("tv", d.S.Series)
	rs, err = b.fillMediaInfo(ctx, token, rs, true)
	if err != nil {
		return nil, err
	}
	return page{Page: 1, TotalPages: 1, TotalResults: len(rs), Results: rs}, nil
}

// discover merges one page of each discoveryItems input (GraphQL input fields, e.g. `sectionId:"x"`),
// keeping only kind ("movie"/"tv") unless it's "".
// ponytail: kind is filtered after paging, fine for the tiny upcoming sets it's used on.
func (b *bridge) discover(kind string, inputs ...string) apiFunc {
	q := `query($o:Int!){`
	for i, in := range inputs {
		q += fmt.Sprintf(` d%d: discoveryItems(input:{%s, limit:%d, offset:$o, includePublic:true}){ totalCount items{%s} }`, i, in, pageSize, discoveryFields)
	}
	q += ` }`
	return func(ctx context.Context, r *http.Request, token string) (any, error) {
		pg := queryInt(r, "page", 1)
		off := (pg - 1) * pageSize
		var d map[string]struct {
			Items      []discoveryItem
			TotalCount int
		}
		if err := b.gql(ctx, token, q, map[string]any{"o": off}, &d); err != nil {
			return nil, err
		}
		var items []discoveryItem
		total, more := 0, false
		for i := range inputs {
			x := d[fmt.Sprint("d", i)]
			items = append(items, x.Items...)
			if len(x.Items) == pageSize { // Scryer's totalCount is only trustworthy when there's more
				total, more = total+max(x.TotalCount, off+pageSize), true
			}
		}
		rs, seen := []result{}, map[string]bool{}
		for _, it := range discoveryResults(items) {
			if k := it.MediaType + strconv.Itoa(it.ID); !seen[k] && (kind == "" || kind == it.MediaType) {
				seen[k] = true
				rs = append(rs, it)
			}
		}
		if more {
			// Ensure at least one additional page is advertised when a full page came back,
			// even if Scryer's totalCount undercounted.
			total = max(total, off+pageSize+1)
		} else {
			total = off + len(rs)
		}
		rs, err := b.fillMediaInfo(ctx, token, rs, true)
		if err != nil {
			return nil, err
		}
		return page{Page: pg, TotalPages: (total + pageSize - 1) / pageSize, TotalResults: total, Results: rs}, nil
	}
}

func (b *bridge) similar(k string) apiFunc {
	return func(ctx context.Context, r *http.Request, token string) (any, error) {
		id, err := pathInt(r, "id")
		if err != nil {
			return nil, err
		}
		if pg := queryInt(r, "page", 1); pg > 1 {
			return page{Page: pg, Results: []result{}}, nil
		}
		key, facet := "tmdb:movie:"+strconv.Itoa(id), "MOVIE"
		if k == "tv" {
			key, facet = "tmdb:series:"+strconv.Itoa(id), "SERIES"
		}
		var d struct {
			N struct{ Items []discoveryItem }
		}
		err = b.gql(ctx, token, `query($k:String!,$f:MediaFacetValue!){ n: discoveryNeighbors(input:{targetKey:$k, facet:$f, limit:20}){ items{`+discoveryFields+`} } }`,
			map[string]any{"k": key, "f": facet}, &d)
		if err != nil {
			return nil, err
		}
		rs, err := b.fillMediaInfo(ctx, token, discoveryResults(d.N.Items), true)
		if err != nil {
			return nil, err
		}
		return page{Page: 1, TotalPages: 1, TotalResults: len(rs), Results: rs}, nil
	}
}

// ---- details ----

type genre struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

func genres(names []string) []genre {
	out := []genre{}
	for _, n := range names {
		out = append(out, genre{hashID(n), n})
	}
	return out
}

type metaMovie struct {
	Name            string
	Year            *int
	Overview        string
	PosterURL       *string
	BackgroundURL   *string
	TmdbReleaseDate *string
	RuntimeMinutes  int
	ImdbID          string
	Status          string
	GenresAndThemes []string
	ExternalRatings []rating
}

const movieFields = `name year overview posterUrl backgroundUrl tmdbReleaseDate runtimeMinutes imdbId status genresAndThemes`

func (b *bridge) movieDetails(ctx context.Context, r *http.Request, token string) (any, error) {
	id, err := pathInt(r, "id")
	if err != nil {
		return nil, err
	}
	extras := b.tmdbExtras(ctx, "movie", id)
	metaKey := "scryer:meta:movie:" + strconv.Itoa(id)
	cachedMeta, hasMeta := cachedGet[metaMovie](b.metaCache, metaKey)
	var d struct {
		Me *struct{ ID string }
		M  *metaMovie
		T  []title
		QP []scryerRequest
		QA []scryerRequest
		L  []struct{ ID, Facet string }
	}
	qHeader, vars := `query($s:[String!]!)`, map[string]any{"s": []string{strconv.Itoa(id)}}
	metaQ := ""
	if !hasMeta {
		qHeader = `query($id:Int!,$s:[String!]!)`
		vars["id"] = id
		metaQ = `m: metadataMovie(input:{tmdbId:$id, language:"en"}){ ` + movieFields + ` }`
	}
	err = b.gql(ctx, token, qHeader+`{ me{id}
		`+metaQ+`
		t: titlesByExternalIds(source:"tmdb", values:$s){`+titleFields+`}
		qp: myMediaRequests(facet:MOVIE, status:PENDING, limit:1000){`+requestFields+`}
		qa: myMediaRequests(facet:MOVIE, status:APPROVED, limit:1000){`+requestFields+`}
		l: libraries(permission:REQUEST){ id facet } }`,
		vars, &d)
	var se *scryerError
	if err != nil && !(errors.As(err, &se) && se.onlyOn("m")) {
		return nil, err
	}
	if d.Me == nil {
		return nil, &httpError{http.StatusUnauthorized, "invalid Scryer API key"}
	}
	lib := newLibrary(d.T, append(d.QP, d.QA...), hashID(d.Me.ID))
	m := d.M
	if hasMeta {
		m = &cachedMeta
	} else if m != nil {
		b.metaCache.set(metaKey, *m)
	}
	if m == nil {
		t := lib.titles["movie:"+strconv.Itoa(id)]
		if t == nil {
			if err != nil {
				return nil, err
			}
			return nil, &httpError{http.StatusNotFound, "movie not found"}
		}
		log.Printf("movie %d: metadata missing (%v), using library title", id, err)
		m = &metaMovie{Name: t.Name, Year: t.Year, Overview: str(t.Overview), PosterURL: t.PosterURL, BackgroundURL: t.BackgroundURL}
	}
	mi := lib.mediaInfo("movie", id)
	if mi == nil {
		b.warmRequestMetadata(token, d.L, "MOVIE", id)
	}
	release := str(m.TmdbReleaseDate)
	if release == "" {
		release = yearDate(m.Year)
	}
	out := map[string]any{
		"id": id, "title": m.Name, "originalTitle": m.Name, "overview": m.Overview,
		"posterPath": imagePath(m.PosterURL), "backdropPath": backdropPath("movie", id, m.BackgroundURL, m.PosterURL),
		"releaseDate": release, "runtime": m.RuntimeMinutes, "imdbId": m.ImdbID, "status": m.Status,
		"genres": genres(m.GenresAndThemes), "mediaInfo": mi,
		"credits": map[string]any{"cast": []any{}, "crew": []any{}},
	}
	ex := <-extras
	maps.Copy(out, ex.fields)
	if m.Overview == "" && ex.overview != "" {
		out["overview"] = ex.overview
	}
	return out, nil
}

type metaSeries struct {
	Name            string
	Year            *int
	FirstAired      string
	Overview        string
	PosterURL       *string
	BackgroundURL   *string
	Network         string
	GenresAndThemes []string
	Seasons         []struct {
		Number      int
		Label       string
		EpisodeType string
	}
}

const seriesFields = `name year firstAired overview posterUrl backgroundUrl network genresAndThemes seasons{number label episodeType}`

func (b *bridge) tvDetails(ctx context.Context, r *http.Request, token string) (any, error) {
	id, err := pathInt(r, "id")
	if err != nil {
		return nil, err
	}
	extras := b.tmdbExtras(ctx, "tv", id)
	metaKey := "scryer:meta:tv:" + strconv.Itoa(id)
	cachedMeta, hasMeta := cachedGet[metaSeries](b.metaCache, metaKey)
	var d struct {
		Me *struct{ ID string }
		S  *metaSeries
		T  []title
		QP []scryerRequest
		QA []scryerRequest
		L  []struct{ ID, Facet string }
	}
	qHeader, vars := `query($s:[String!]!)`, map[string]any{"s": []string{strconv.Itoa(id)}}
	metaQ := ""
	if !hasMeta {
		qHeader = `query($id:Int!,$s:[String!]!)`
		vars["id"] = id
		metaQ = `s: metadataSeries(input:{tmdbId:$id, language:"en", includeEpisodes:false}){` + seriesFields + `}`
	}
	err = b.gql(ctx, token, qHeader+`{ me{id}
		`+metaQ+`
		t: titlesByExternalIds(source:"tmdb", values:$s){`+titleFields+`}
		qp: myMediaRequests(status:PENDING, limit:1000){`+requestFields+`}
		qa: myMediaRequests(status:APPROVED, limit:1000){`+requestFields+`}
		l: libraries(permission:REQUEST){ id facet } }`,
		vars, &d)
	var se *scryerError
	if err != nil && !(errors.As(err, &se) && se.onlyOn("s")) {
		return nil, err
	}
	if d.Me == nil {
		return nil, &httpError{http.StatusUnauthorized, "invalid Scryer API key"}
	}
	lib := newLibrary(d.T, append(d.QP, d.QA...), hashID(d.Me.ID))
	t := lib.titles["tv:"+strconv.Itoa(id)]
	s := d.S
	if hasMeta {
		s = &cachedMeta
	} else if s != nil {
		b.metaCache.set(metaKey, *s)
	}
	if s == nil { // metadata failed: fall back to the library title
		if t == nil {
			if err != nil {
				return nil, err
			}
			return nil, &httpError{http.StatusNotFound, "series not found"}
		}
		log.Printf("tv %d: metadata failed (%v), using library title", id, err)
		s = &metaSeries{Name: t.Name, Year: t.Year, Overview: str(t.Overview), PosterURL: t.PosterURL, BackgroundURL: t.BackgroundURL}
	}
	mi := lib.mediaInfo("tv", id)
	if mi == nil {
		b.warmRequestMetadata(token, d.L, tvFacet(s.GenresAndThemes, t), id)
	}
	episodes := map[int]*int{}
	if t != nil {
		for _, c := range t.Collections {
			if n, err := strconv.Atoi(c.CollectionIndex); err == nil && c.CollectionType == "SEASON" {
				episodes[n] = c.EpisodesTotal
			}
		}
	}
	byNum := map[int]struct {
		label    string
		official bool
	}{}
	for _, x := range s.Seasons {
		if x.Number <= 0 {
			continue // ignore Season 0 (Specials) shells; Scryer monitors regular seasons only
		}
		cur, exists := byNum[x.Number]
		official := x.EpisodeType == "official"
		if !exists || (!cur.official && official) {
			byNum[x.Number] = struct {
				label    string
				official bool
			}{label: x.Label, official: official}
		}
	}
	seasons := make([]season, 0, len(byNum))
	for n, x := range byNum {
		seasons = append(seasons, season{ID: n, SeasonNumber: n, Name: x.label, EpisodeCount: episodes[n]})
	}
	slices.SortFunc(seasons, func(a, b season) int { return a.SeasonNumber - b.SeasonNumber })
	first := s.FirstAired
	if first == "" {
		first = yearDate(s.Year)
	}
	networks := []genre{}
	if s.Network != "" {
		networks = append(networks, genre{hashID(s.Network), s.Network})
	}
	out := map[string]any{
		"id": id, "name": s.Name, "originalName": s.Name, "overview": s.Overview,
		"posterPath": imagePath(s.PosterURL), "backdropPath": backdropPath("tv", id, s.BackgroundURL, s.PosterURL),
		"firstAirDate": first, "genres": genres(s.GenresAndThemes), "networks": networks,
		"seasons": seasons, "numberOfSeason": len(seasons), "mediaInfo": mi,
		"credits": map[string]any{"cast": []any{}, "crew": []any{}},
	}
	ex := <-extras
	maps.Copy(out, ex.fields)
	if s.Overview == "" && ex.overview != "" {
		out["overview"] = ex.overview
	}
	return out, nil
}

func (b *bridge) ratings(k string) apiFunc {
	return func(ctx context.Context, r *http.Request, token string) (any, error) {
		id, err := pathInt(r, "id")
		if err != nil {
			return nil, err
		}
		field := `m: metadataMovie(input:{tmdbId:$id})`
		if k == "tv" {
			field = `m: metadataSeries(input:{tmdbId:$id, includeEpisodes:false})`
		}
		var d struct {
			M *struct {
				Name            string
				Year            *int
				ExternalRatings []rating
			}
		}
		if err := b.gql(ctx, token, `query($id:Int!){ `+field+`{ name year externalRatings{source score normalized} } }`, map[string]any{"id": id}, &d); err != nil {
			return nil, err
		}
		if d.M == nil {
			return nil, &httpError{http.StatusNotFound, "title not found"}
		}
		out := map[string]any{"title": d.M.Name, "year": d.M.Year}
		if v := ratingScore(d.M.ExternalRatings, "tomatoes"); v != nil {
			out["criticsScore"] = *v
		}
		// Wholphin shows this as a star out of 10, and only for movies. New titles often have no
		// Rotten Tomatoes audience score yet, so fall back to the general ones.
		if v := ratingScore(d.M.ExternalRatings, "popcorn", "imdb", "tmdb", "trakt"); v != nil && k == "movie" {
			out["audienceScore"] = *v
		}
		return out, nil
	}
}

// ---- requests ----

func (b *bridge) listRequests(ctx context.Context, r *http.Request, token string) (any, error) {
	take := min(queryInt(r, "take", 50), maxRequestLimit)
	skip := queryInt(r, "skip", 0)
	var d struct {
		Me *struct{ ID, Username string }
		Q  []scryerRequest
	}
	err := b.gql(ctx, token, `query($l:Int!,$o:Int!){ me{id username} q: myMediaRequests(limit:$l, offset:$o){`+requestFields+`} }`,
		map[string]any{"l": take, "o": skip}, &d)
	if err != nil {
		return nil, err
	}
	if d.Me == nil {
		return nil, &httpError{http.StatusUnauthorized, "invalid Scryer API key"}
	}
	lib := &library{meID: hashID(d.Me.ID)}
	rows := []mediaRequest{}
	for _, q := range d.Q {
		tmdb := tmdbOf(q.ExternalIDs)
		if q.Status == "CANCELED" || tmdb == 0 {
			continue
		}
		mr := lib.toRequest(q, tmdb)
		mr.RequestedBy.Username, mr.RequestedBy.DisplayName = d.Me.Username, d.Me.Username
		rows = append(rows, mr)
	}
	pages, total := skip/take+1, skip+len(d.Q)
	if len(d.Q) == take { // Scryer has no count: advertise one more page while pages are full
		pages++
		total += take
	} else if skip == 0 {
		total = len(rows)
	}
	return map[string]any{
		"pageInfo": map[string]int{"page": skip/take + 1, "pages": pages, "results": total},
		"results":  rows,
	}, nil
}

func tvFacet(genresAndThemes []string, t *title) string {
	if t != nil {
		return t.Facet
	}
	for _, g := range genresAndThemes {
		if strings.EqualFold(g, "anime") {
			return "ANIME"
		}
	}
	return "SERIES"
}

// warmRequestMetadata stages a title's metadata in Scryer in the background while the user is
// viewing its detail page, so clicking Request submits without waiting on Scryer's metadata gateway.
func (b *bridge) warmRequestMetadata(token string, libs []struct{ ID, Facet string }, facet string, tmdbID int) {
	libID := ""
	for _, l := range libs {
		if l.Facet == facet {
			libID = l.ID
			break
		}
	}
	if libID == "" {
		return
	}
	key := "scryer:staged:" + facet + ":" + strconv.Itoa(tmdbID)
	if _, ok := cachedGet[bool](b.metaCache, key); ok {
		return
	}
	b.bgWG.Add(1)
	go func() {
		defer b.bgWG.Done()
		ctx, cancel := context.WithTimeout(b.bgCtx, 15*time.Second)
		defer cancel()
		cached(ctx, b.metaCache, key, func() (bool, bool) {
			in := map[string]any{
				"libraryId":   libID,
				"facet":       facet,
				"externalIds": []map[string]string{{"source": "tmdb", "value": strconv.Itoa(tmdbID)}},
			}
			if err := b.gql(ctx, token, `mutation($in:StageMediaRequestMetadataInput!){ stageMyRequestMetadata(input:$in){ metadataPartial } }`, map[string]any{"in": in}, nil); err != nil {
				return false, false
			}
			return true, true
		})
	}()
}

func (b *bridge) createRequest(ctx context.Context, r *http.Request, token string) (any, error) {
	var body struct {
		MediaType string `json:"mediaType"`
		MediaID   int    `json:"mediaId"`
		Seasons   []int  `json:"seasons"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.MediaID <= 0 || (body.MediaType != "movie" && body.MediaType != "tv") {
		return nil, &httpError{http.StatusBadRequest, "need mediaType movie|tv and mediaId"}
	}
	seasons := cleanSeasons(body.Seasons)

	metaKey := "scryer:meta:" + body.MediaType + ":" + strconv.Itoa(body.MediaID)
	cachedMovie, hasMovie := metaMovie{}, false
	cachedSeries, hasSeries := metaSeries{}, false
	if body.MediaType == "movie" {
		cachedMovie, hasMovie = cachedGet[metaMovie](b.metaCache, metaKey)
	} else {
		cachedSeries, hasSeries = cachedGet[metaSeries](b.metaCache, metaKey)
	}

	var d struct {
		Me *struct{ ID string }
		M  *metaMovie
		S  *metaSeries
		T  []title
		L  []struct{ ID, Facet string }
	}
	qHeader, vars := `query($s:[String!]!)`, map[string]any{"s": []string{strconv.Itoa(body.MediaID)}}
	meta := ""
	switch {
	case body.MediaType == "movie" && !hasMovie:
		qHeader = `query($id:Int!,$s:[String!]!)`
		vars["id"] = body.MediaID
		meta = `m: metadataMovie(input:{tmdbId:$id, language:"en"}){ ` + movieFields + ` }`
	case body.MediaType == "tv" && !hasSeries:
		qHeader = `query($id:Int!,$s:[String!]!)`
		vars["id"] = body.MediaID
		meta = `s: metadataSeries(input:{tmdbId:$id, language:"en", includeEpisodes:false}){` + seriesFields + `}`
	}
	err := b.gql(ctx, token, qHeader+`{ me{id} `+meta+`
		t: titlesByExternalIds(source:"tmdb", values:$s){ name facet year externalIds{source value} }
		l: libraries(permission:REQUEST){ id facet } }`, vars, &d)
	var se *scryerError
	if err != nil && !(errors.As(err, &se) && se.onlyOn("m", "s")) {
		return nil, err
	}
	if d.Me == nil {
		return nil, &httpError{http.StatusUnauthorized, "invalid Scryer API key"}
	}
	if hasMovie {
		d.M = &cachedMovie
	} else if d.M != nil {
		b.metaCache.set(metaKey, *d.M)
	}
	if hasSeries {
		d.S = &cachedSeries
	} else if d.S != nil {
		b.metaCache.set(metaKey, *d.S)
	}

	in := map[string]any{"externalIds": []map[string]string{{"source": "tmdb", "value": strconv.Itoa(body.MediaID)}}}
	var t *title
	for i := range d.T {
		if kind(d.T[i].Facet) == body.MediaType {
			t = &d.T[i]
		}
	}
	facet := "MOVIE"
	switch {
	case body.MediaType == "movie" && d.M != nil:
		in["title"], in["year"], in["overview"] = d.M.Name, d.M.Year, d.M.Overview
		if d.M.RuntimeMinutes > 0 {
			in["runtimeMinutes"] = d.M.RuntimeMinutes
		}
	case body.MediaType == "tv" && d.S != nil:
		in["title"], in["year"], in["overview"] = d.S.Name, d.S.Year, d.S.Overview
		facet = tvFacet(d.S.GenresAndThemes, nil)
	case t != nil:
		in["title"], in["year"] = t.Name, t.Year
	default:
		return nil, &httpError{http.StatusBadRequest, "no metadata for tmdb " + strconv.Itoa(body.MediaID)}
	}
	if t != nil {
		facet = t.Facet // a title already in a library keeps its facet
	}
	in["facet"] = facet
	for _, l := range d.L {
		if l.Facet == facet {
			in["libraryId"] = l.ID
			break
		}
	}
	if in["libraryId"] == nil {
		return nil, &httpError{http.StatusForbidden, "no " + facet + " library you can request in (accounts with Manage Titles can't request)"}
	}
	reqSeasons := []season{}
	if body.MediaType == "tv" && len(seasons) > 0 {
		// Scryer drops the selection unless the monitor type is ADVANCED.
		in["requestedMonitorType"] = "ADVANCED"
		in["requestedMonitorSelection"] = map[string]any{"seasonNumbers": seasons}
		for _, n := range seasons {
			reqSeasons = append(reqSeasons, season{ID: n, SeasonNumber: n, Status: 1})
		}
	}

	reqID := "dry-run"
	if b.dryRun {
		var p struct {
			P struct {
				Outcome         string
				MetadataPartial bool
				FallbackReason  *string
			}
		}
		if err := b.gql(ctx, token, `query($in:SubmitMediaRequestInput!){ p: previewMyRequestDecision(input:$in){ outcome metadataPartial fallbackReason } }`, map[string]any{"in": in}, &p); err != nil {
			return nil, err
		}
		log.Printf("DRY RUN request %s %d %v: outcome=%s metadataPartial=%v", facet, body.MediaID, in["title"], p.P.Outcome, p.P.MetadataPartial)
	} else {
		var m struct{ R struct{ RequestID string } }
		if err := b.gql(ctx, token, `mutation($in:SubmitMediaRequestInput!){ r: submitMediaRequest(input:$in){ requestId } }`, map[string]any{"in": in}, &m); err != nil {
			return nil, err
		}
		reqID = m.R.RequestID
		log.Printf("request %s %d %v: %s", facet, body.MediaID, in["title"], reqID)
	}
	return withStatus{http.StatusCreated, mediaRequest{
		ID: hashID(reqID), Status: 1, Type: body.MediaType, Seasons: reqSeasons,
		RequestedBy: seerrUser{ID: hashID(d.Me.ID)},
		Media:       &mediaInfo{ID: body.MediaID, TmdbID: body.MediaID, MediaType: body.MediaType, Requests: []mediaRequest{}},
	}}, nil
}

// updateRequest replaces the seasons of a pending TV request. Wholphin sends the full new set.
func (b *bridge) updateRequest(ctx context.Context, r *http.Request, token string) (any, error) {
	id, err := pathInt(r, "id")
	if err != nil {
		return nil, err
	}
	var body struct {
		Seasons []int `json:"seasons"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return nil, &httpError{http.StatusBadRequest, "need at least one season"}
	}
	seasons := cleanSeasons(body.Seasons)
	if len(seasons) == 0 {
		return nil, &httpError{http.StatusBadRequest, "need at least one season"}
	}
	var d struct {
		Me *struct{ ID string }
		Q  []struct {
			scryerRequest
			RequestedQualityProfileID *string
		}
	}
	if err := b.gql(ctx, token, `{ me{id} q: myMediaRequests(status:PENDING, limit:1000){ `+requestFields+` requestedQualityProfileId } }`, nil, &d); err != nil {
		return nil, err
	}
	if d.Me == nil {
		return nil, &httpError{http.StatusUnauthorized, "invalid Scryer API key"}
	}
	for _, q := range d.Q {
		if hashID(q.ID) != id {
			continue
		}
		if q.Facet == "MOVIE" {
			return nil, &httpError{http.StatusBadRequest, "only TV requests have seasons to change"}
		}
		if q.RequestedQualityProfileID == nil {
			return nil, &httpError{http.StatusBadGateway, "request has no quality profile to keep"}
		}
		in := map[string]any{
			"requestId": q.ID, "requestedQualityProfileId": *q.RequestedQualityProfileID, // required, so resend the current one
			"requestedMonitorType":      "ADVANCED",
			"requestedMonitorSelection": monitorSelection{seasons},
		}
		out := q.scryerRequest
		if b.dryRun {
			log.Printf("DRY RUN update request %s %q: seasons %v", q.ID, q.Title, seasons)
			out.Selection = &monitorSelection{seasons}
		} else {
			var m struct{ U scryerRequest }
			if err := b.gql(ctx, token, `mutation($in:UpdateMediaRequestInput!){ u: updateMyMediaRequest(input:$in){ `+requestFields+` } }`, map[string]any{"in": in}, &m); err != nil {
				return nil, err
			}
			log.Printf("updated request %s %q: seasons %v", q.ID, q.Title, seasons)
			out = m.U
		}
		return newLibrary(nil, nil, hashID(d.Me.ID)).toRequest(out, tmdbOf(out.ExternalIDs)), nil
	}
	return nil, &httpError{http.StatusNotFound, "no pending request with that id"}
}

func (b *bridge) deleteRequest(ctx context.Context, r *http.Request, token string) (any, error) {
	id, err := pathInt(r, "id")
	if err != nil {
		return nil, err
	}
	var d struct{ Q []struct{ ID, Title string } }
	if err := b.gql(ctx, token, `{ q: myMediaRequests(status:PENDING, limit:1000){ id title } }`, nil, &d); err != nil {
		return nil, err
	}
	for _, q := range d.Q {
		if hashID(q.ID) == id {
			if b.dryRun {
				log.Printf("DRY RUN cancel request %s %q", q.ID, q.Title)
				return withStatus{http.StatusNoContent, nil}, nil
			}
			if err := b.gql(ctx, token, `mutation($id:ID!){ c: cancelMyMediaRequest(requestId:$id){ requestId } }`, map[string]any{"id": q.ID}, nil); err != nil {
				return nil, err
			}
			log.Printf("canceled request %s", q.ID)
			return withStatus{http.StatusNoContent, nil}, nil
		}
	}
	return nil, &httpError{http.StatusNotFound, "no pending request with that id"}
}

// ---- images ----

func (b *bridge) imageProxy(w http.ResponseWriter, r *http.Request) {
	exists := func(path string) bool {
		return cached(r.Context(), b.cache, "scryer:"+path, func() (string, bool) {
			req, err := http.NewRequestWithContext(r.Context(), http.MethodHead, b.scryerURL+path, nil)
			if err != nil {
				return "", false
			}
			resp, err := b.client.Do(req)
			if err != nil {
				return "", false
			}
			resp.Body.Close()
			switch resp.StatusCode {
			case http.StatusOK:
				return "1", true
			case http.StatusNotFound:
				return "", true
			}
			return "", false // don't remember outages
		}) != ""
	}
	u := imageRedirect(b.scryerPublicURL, r.PathValue("size"), r.PathValue("hash"), exists, b.tmdbBackdrop(r.Context()))
	if u == "" {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, u, http.StatusFound)
}

// ---- bounded TTL cache with singleflight ----

type cacheEntry struct {
	v     any
	until time.Time
}

type cacheFlight struct {
	done     chan struct{}
	v        any
	ok       bool
	canceled bool
}

type ttlCache struct {
	mu       sync.Mutex
	ttl      time.Duration
	maxSize  int
	m        map[string]cacheEntry
	inflight map[string]*cacheFlight
}

func newTTLCache(ttl time.Duration, maxSize int) *ttlCache {
	return &ttlCache{
		ttl:      ttl,
		maxSize:  maxSize,
		m:        map[string]cacheEntry{},
		inflight: map[string]*cacheFlight{},
	}
}

func cachedGet[T any](c *ttlCache, key string) (T, bool) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, hit := c.m[key]; hit {
		if now.Before(e.until) {
			return e.v.(T), true
		}
		delete(c.m, key)
	}
	var zero T
	return zero, false
}

func (c *ttlCache) set(key string, v any) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.storeLocked(key, v, now)
}

func (c *ttlCache) storeLocked(key string, v any, now time.Time) {
	if _, exists := c.m[key]; !exists && c.maxSize > 0 && len(c.m) >= c.maxSize {
		for k, e := range c.m {
			if !now.Before(e.until) {
				delete(c.m, k)
			}
		}
		// Still full after sweeping expired entries: evict the earliest-expiring key.
		if len(c.m) >= c.maxSize {
			var oldestKey string
			var oldest time.Time
			for k, e := range c.m {
				if oldestKey == "" || e.until.Before(oldest) {
					oldestKey, oldest = k, e.until
				}
			}
			if oldestKey != "" {
				delete(c.m, oldestKey)
			}
		}
	}
	c.m[key] = cacheEntry{v: v, until: now.Add(c.ttl)}
}

// cached returns f's value for key, deduplicating concurrent misses and remembering
// definitive answers for c.ttl.
func cached[T any](ctx context.Context, c *ttlCache, key string, f func() (v T, ok bool)) T {
	for {
		now := time.Now()
		c.mu.Lock()
		if e, hit := c.m[key]; hit {
			if now.Before(e.until) {
				c.mu.Unlock()
				return e.v.(T)
			}
			delete(c.m, key)
		}
		if fl, busy := c.inflight[key]; busy {
			c.mu.Unlock()
			select {
			case <-fl.done:
				if fl.ok || !fl.canceled {
					if fl.v == nil {
						var zero T
						return zero
					}
					return fl.v.(T)
				}
				if ctx.Err() != nil {
					var zero T
					return zero
				}
				// Previous caller was canceled; retry with our own context.
				continue
			case <-ctx.Done():
				var zero T
				return zero
			}
		}
		fl := &cacheFlight{done: make(chan struct{})}
		c.inflight[key] = fl
		c.mu.Unlock()

		var v T
		var ok bool
		func() {
			defer func() {
				c.mu.Lock()
				fl.v, fl.ok = v, ok
				if ok {
					c.storeLocked(key, v, time.Now())
				} else if ctx.Err() != nil {
					fl.canceled = true
				}
				delete(c.inflight, key)
				close(fl.done)
				c.mu.Unlock()
			}()
			v, ok = f()
		}()
		return v
	}
}
