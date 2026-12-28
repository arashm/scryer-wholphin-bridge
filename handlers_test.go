package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

type gqlRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

func newTestBridge(t *testing.T, scryerHandler, tmdbHandler http.HandlerFunc, tmdbKey string, dryRun bool) (*bridge, http.Handler) {
	t.Helper()
	scryerSrv := httptest.NewServer(scryerHandler)
	t.Cleanup(scryerSrv.Close)

	b := newBridge(scryerSrv.URL, scryerSrv.URL, tmdbKey, dryRun)
	t.Cleanup(b.close)
	if tmdbHandler != nil {
		tmdbSrv := httptest.NewServer(tmdbHandler)
		t.Cleanup(tmdbSrv.Close)
		b.tmdbBaseURL = tmdbSrv.URL
	}
	return b, b.routes()
}

func doReq(t *testing.T, h http.Handler, method, target, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, r)
	if key != "" {
		req.Header.Set("X-Api-Key", key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder, out any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
}

func TestHealthzAndPublicSettings(t *testing.T) {
	_, h := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {}, nil, "", false)
	rec := doReq(t, h, http.MethodGet, "/healthz", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz = %d", rec.Code)
	}
	rec = doReq(t, h, http.MethodGet, "/api/v1/settings/public", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("/settings/public = %d", rec.Code)
	}
}

func TestGQLNon2xxJSONStatus(t *testing.T) {
	for _, tc := range []struct {
		scryerStatus int
		wantStatus   int
	}{
		{http.StatusUnauthorized, http.StatusUnauthorized},
		{http.StatusForbidden, http.StatusForbidden},
		{http.StatusServiceUnavailable, http.StatusBadGateway},
	} {
		_, h := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.scryerStatus)
			w.Write([]byte(`{"error":"upstream"}`))
		}, nil, "", false)
		rec := doReq(t, h, http.MethodGet, "/api/v1/auth/me", "k", "")
		if rec.Code != tc.wantStatus {
			t.Errorf("scryer HTTP %d -> bridge HTTP %d, want %d", tc.scryerStatus, rec.Code, tc.wantStatus)
		}
	}
}

func TestMovieAndRatingsNilMetadataNoPanic(t *testing.T) {
	_, h := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":{"me":{"id":"u1"},"m":null,"t":[],"qp":[],"qa":[]}}`))
	}, nil, "", false)

	if rec := doReq(t, h, http.MethodGet, "/api/v1/movie/42", "k", ""); rec.Code != http.StatusNotFound {
		t.Errorf("movie null metadata = %d, want 404", rec.Code)
	}
	if rec := doReq(t, h, http.MethodGet, "/api/v1/movie/42/ratings", "k", ""); rec.Code != http.StatusNotFound {
		t.Errorf("ratings null metadata = %d, want 404", rec.Code)
	}
}

func TestDetailsTMDBExtrasCacheAndContentRatings(t *testing.T) {
	var tmdbHits atomic.Int32
	_, h := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound) // force backdrop fallback to TMDB
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":{
			"me":{"id":"u1"},
			"s":{"name":"Show","year":2024,"overview":"","posterUrl":"/images/media/aa11/w250","backgroundUrl":"/images/media/bb22/w1280","seasons":[
				{"number":0,"label":"Specials","episodeType":"official"},
				{"number":2,"label":"Season 2","episodeType":"official"},
				{"number":1,"label":"Season 1 (DVD)","episodeType":"dvd"},
				{"number":1,"label":"Season 1","episodeType":"official"}
			]},
			"t":[],"qp":[],"qa":[]
		}}`))
	}, func(w http.ResponseWriter, r *http.Request) {
		tmdbHits.Add(1)
		if !strings.Contains(r.URL.RawQuery, "content_ratings") {
			t.Errorf("expected content_ratings in append_to_response, got %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{
			"overview":"TMDB overview",
			"backdrop_path":"/tvbg.jpg",
			"tagline":"Tag!",
			"credits":{"cast":[{"id":1,"name":"Actor"}],"crew":[]},
			"videos":{"results":[]},
			"content_ratings":{"results":[{"iso_3166_1":"US","rating":"TV-MA"},{"iso_3166_1":"DE","rating":""}]}
		}`))
	}, "test-key", false)

	rec := doReq(t, h, http.MethodGet, "/api/v1/tv/99", "k", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("tv details = %d: %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Overview       string   `json:"overview"`
		BackdropPath   string   `json:"backdropPath"`
		EpisodeRunTime []int    `json:"episodeRunTime"`
		NumberOfSeason int      `json:"numberOfSeason"`
		Seasons        []season `json:"seasons"`
		ContentRatings struct {
			Results []tmdbContentRating `json:"results"`
		} `json:"contentRatings"`
	}
	decodeBody(t, rec, &got)
	if got.Overview != "TMDB overview" {
		t.Errorf("overview = %q, want TMDB fallback", got.Overview)
	}
	if got.EpisodeRunTime == nil {
		t.Error("episodeRunTime should be [] not null")
	}
	if got.NumberOfSeason != 2 || len(got.Seasons) != 2 ||
		got.Seasons[0].SeasonNumber != 1 || got.Seasons[0].Name != "Season 1" ||
		got.Seasons[1].SeasonNumber != 2 || got.Seasons[1].Name != "Season 2" {
		t.Errorf("seasons = %+v (numberOfSeason=%d), want [Season 1, Season 2] without Season 0 or duplicates", got.Seasons, got.NumberOfSeason)
	}
	if len(got.ContentRatings.Results) != 1 || got.ContentRatings.Results[0].Rating != "TV-MA" {
		t.Errorf("contentRatings = %+v", got.ContentRatings.Results)
	}

	// Subsequent backdrop request should hit the cache populated by tmdbExtras (no second TMDB call).
	imgRec := doReq(t, h, http.MethodGet, "/imageproxy/tmdb/t/p/w1920_and_h1080_multi_faces"+got.BackdropPath, "", "")
	if imgRec.Code != http.StatusFound || imgRec.Header().Get("Location") != "https://image.tmdb.org/t/p/w1280/tvbg.jpg" {
		t.Errorf("image proxy = %d loc=%q", imgRec.Code, imgRec.Header().Get("Location"))
	}
	if tmdbHits.Load() != 1 {
		t.Errorf("TMDB called %d times, want 1 (extras should warm backdrop cache)", tmdbHits.Load())
	}
}

func TestDiscoverUndercountAdvertisesNextPage(t *testing.T) {
	items := make([]discoveryItem, pageSize)
	for i := range items {
		items[i] = discoveryItem{
			TargetKind:   "movie",
			DisplayTitle: "M" + strconv.Itoa(i+1),
			ExternalIDs: []struct {
				Source string `json:"source"`
				ID     string `json:"id"`
			}{{Source: "tmdb", ID: strconv.Itoa(100 + i)}},
		}
	}
	_, h := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {
		var req gqlRequest
		json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "discoveryItems") {
			// Scryer undercounts totalCount (10 < 20) even though a full page of 20 was returned.
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"d0": map[string]any{"totalCount": 10, "items": items},
			}})
			return
		}
		w.Write([]byte(`{"data":{"me":{"id":"u1"},"t":[],"qp":[],"qa":[]}}`))
	}, nil, "", false)

	rec := doReq(t, h, http.MethodGet, "/api/v1/discover/trending?page=1", "k", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("discover = %d: %s", rec.Code, rec.Body.String())
	}
	var pg page
	decodeBody(t, rec, &pg)
	if pg.TotalPages < 2 {
		t.Errorf("TotalPages = %d, want >= 2 when a full page is returned", pg.TotalPages)
	}
}

func TestTMDBDiscoverDefaultsAndNoRedundantOverviewCalls(t *testing.T) {
	var gotQuery string
	var tmdbPaths []string
	_, h := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":{"me":{"id":"u1"},"t":[],"qp":[],"qa":[]}}`))
	}, func(w http.ResponseWriter, r *http.Request) {
		tmdbPaths = append(tmdbPaths, r.URL.Path)
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		// Intentionally empty overview to verify bridge does NOT fire /movie/101 to refetch it.
		w.Write([]byte(`{"total_pages":1,"total_results":1,"results":[{"id":101,"title":"No Overview","overview":""}]}`))
	}, "test-key", false)

	rec := doReq(t, h, http.MethodGet, "/api/v1/discover/movies?watchProviders=8,9&certification=PG-13&language=ja", "k", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("discover = %d: %s", rec.Code, rec.Body.String())
	}
	if len(tmdbPaths) != 1 || tmdbPaths[0] != "/discover/movie" {
		t.Errorf("unexpected TMDB calls: %v", tmdbPaths)
	}
	for _, want := range []string{"with_watch_providers=8%7C9", "watch_region=US", "certification=PG-13", "certification_country=US", "with_original_language=ja"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("TMDB query %q missing %q", gotQuery, want)
		}
	}
}

func TestPersonCreditsDeduplicatesIDsAndSkipsOverviewRefetch(t *testing.T) {
	var lookupIDs []string
	var tmdbPaths []string
	_, h := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {
		var req gqlRequest
		json.NewDecoder(r.Body).Decode(&req)
		if raw, ok := req.Variables["ids"].([]any); ok {
			for _, x := range raw {
				lookupIDs = append(lookupIDs, x.(string))
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":{"me":{"id":"u1"},"t":[],"qp":[],"qa":[]}}`))
	}, func(w http.ResponseWriter, r *http.Request) {
		tmdbPaths = append(tmdbPaths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{
			"cast":[{"id":7,"media_type":"movie","title":"A","overview":""}],
			"crew":[{"id":7,"media_type":"movie","title":"A","job":"Director","overview":""},{"id":7,"media_type":"movie","title":"A","job":"Producer","overview":""}]
		}`))
	}, "test-key", false)

	rec := doReq(t, h, http.MethodGet, "/api/v1/person/5/combined_credits", "k", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("personCredits = %d: %s", rec.Code, rec.Body.String())
	}
	if !slices.Equal(lookupIDs, []string{"7"}) {
		t.Errorf("lookup ids = %v, want deduplicated [7]", lookupIDs)
	}
	if len(tmdbPaths) != 1 {
		t.Errorf("TMDB called %v, want only combined_credits", tmdbPaths)
	}
}

func TestTMDBOnlyEndpointsRequireValidAuth(t *testing.T) {
	var tmdbCalls atomic.Int32
	_, h := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":{"me":null}}`))
	}, func(w http.ResponseWriter, r *http.Request) {
		tmdbCalls.Add(1)
		w.Write([]byte(`{"genres":[]}`))
	}, "test-key", false)

	for _, path := range []string{"/api/v1/discover/genreslider/movie", "/api/v1/watchproviders/movies"} {
		rec := doReq(t, h, http.MethodGet, path, "bad-key", "")
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s with bad key = %d, want 401", path, rec.Code)
		}
	}
	if tmdbCalls.Load() != 0 {
		t.Errorf("TMDB was called %d times for unauthorized requests", tmdbCalls.Load())
	}
}

func TestDryRunBlocksCreateUpdateAndDeleteMutations(t *testing.T) {
	reqUUID := "req-123"
	var mutations []string
	_, h := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {
		var req gqlRequest
		json.NewDecoder(r.Body).Decode(&req)
		if strings.HasPrefix(strings.TrimSpace(req.Query), "mutation") {
			mutations = append(mutations, req.Query)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(req.Query, "previewMyRequestDecision"):
			w.Write([]byte(`{"data":{"p":{"outcome":"AUTO_APPROVE","metadataPartial":false}}}`))
		case strings.Contains(req.Query, "metadataSeries"):
			w.Write([]byte(`{"data":{"me":{"id":"u1"},"s":{"name":"Show","year":2024,"overview":"x","genresAndThemes":[]},"t":[],"l":[{"id":"lib1","facet":"SERIES"}]}}`))
		case strings.Contains(req.Query, "requestedQualityProfileId"):
			w.Write([]byte(`{"data":{"me":{"id":"u1"},"q":[{"id":"` + reqUUID + `","facet":"SERIES","status":"PENDING","title":"Show","externalIds":[{"source":"tmdb","value":"10"}],"requestedQualityProfileId":"qp1"}]}}`))
		default:
			w.Write([]byte(`{"data":{"q":[{"id":"` + reqUUID + `","title":"Show"}]}}`))
		}
	}, nil, "", true)

	// POST /request (dry run)
	rec := doReq(t, h, http.MethodPost, "/api/v1/request", "k", `{"mediaType":"tv","mediaId":10,"seasons":[2,1,2,0]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /request = %d: %s", rec.Code, rec.Body.String())
	}
	var created mediaRequest
	decodeBody(t, rec, &created)
	if len(created.Seasons) != 2 || created.Seasons[0].SeasonNumber != 1 || created.Seasons[1].SeasonNumber != 2 {
		t.Errorf("created seasons = %+v, want [1 2]", created.Seasons)
	}

	// PUT /request/{id} (dry run)
	idStr := strconv.Itoa(hashID(reqUUID))
	rec = doReq(t, h, http.MethodPut, "/api/v1/request/"+idStr, "k", `{"seasons":[3,1]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /request = %d: %s", rec.Code, rec.Body.String())
	}

	// DELETE /request/{id} (dry run)
	rec = doReq(t, h, http.MethodDelete, "/api/v1/request/"+idStr, "k", "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /request = %d: %s", rec.Code, rec.Body.String())
	}

	if len(mutations) != 0 {
		t.Errorf("dryRun executed mutations: %v", mutations)
	}
}

func TestScryerErrorStatusPriority(t *testing.T) {
	se := &scryerError{errs: []gqlErr{
		{Message: "other"},
		{Message: "auth", Extensions: struct {
			Code   string `json:"code"`
			Reason string `json:"reason"`
		}{Code: "AUTHENTICATION_REQUIRED"}},
	}}
	if got := se.status(); got != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", got)
	}
	if got := (&scryerError{}).status(); got != http.StatusBadGateway {
		t.Errorf("empty scryerError status = %d, want 502", got)
	}
}

func TestMovieRequestFlowReusesCachedMetadataAndStages(t *testing.T) {
	var metaCalls, stageCalls, submitCalls, tmdbCalls atomic.Int32
	var pending atomic.Bool
	stagedCh := make(chan struct{}, 1)

	_, h := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {
		var req gqlRequest
		json.NewDecoder(r.Body).Decode(&req)
		if !strings.Contains(req.Query, "metadataMovie") && strings.Contains(req.Query, "$id") {
			t.Errorf("unused $id variable in query: %s", req.Query)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(req.Query, "stageMyRequestMetadata"):
			stageCalls.Add(1)
			select {
			case stagedCh <- struct{}{}:
			default:
			}
			w.Write([]byte(`{"data":{"stageMyRequestMetadata":{"metadataPartial":false}}}`))
		case strings.Contains(req.Query, "submitMediaRequest"):
			submitCalls.Add(1)
			pending.Store(true)
			w.Write([]byte(`{"data":{"r":{"requestId":"req-movie-42"}}}`))
		default:
			if strings.Contains(req.Query, "metadataMovie") {
				metaCalls.Add(1)
			}
			qp := `[]`
			if pending.Load() {
				qp = `[{"id":"req-movie-42","facet":"MOVIE","status":"PENDING","title":"Dune","externalIds":[{"source":"tmdb","value":"42"}]}]`
			}
			w.Write([]byte(`{"data":{
				"me":{"id":"u1"},
				"m":{"name":"Dune","year":2021,"overview":"Spice","runtimeMinutes":155,"genresAndThemes":["Sci-Fi"]},
				"t":[],
				"qp":` + qp + `,
				"qa":[],
				"l":[{"id":"lib-movies","facet":"MOVIE"}]
			}}`))
		}
	}, func(w http.ResponseWriter, r *http.Request) {
		tmdbCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"overview":"Spice","backdrop_path":"/dune.jpg","tagline":"Fear is the mind-killer","credits":{"cast":[],"crew":[]},"videos":{"results":[]},"release_dates":{"results":[]}}`))
	}, "test-key", false)

	// 1. Open movie detail page: fetches Scryer metadata + TMDB extras and stages metadata in background.
	rec := doReq(t, h, http.MethodGet, "/api/v1/movie/42", "k", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("initial GET /movie/42 = %d: %s", rec.Code, rec.Body.String())
	}
	<-stagedCh

	// 2. Click Request: reuses cached Scryer metadata (no metadataMovie query).
	rec = doReq(t, h, http.MethodPost, "/api/v1/request", "k", `{"mediaType":"movie","mediaId":42}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /request = %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Wholphin refreshes movie detail page: reuses both Scryer metadata and TMDB extras, sees Pending.
	rec = doReq(t, h, http.MethodGet, "/api/v1/movie/42", "k", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh GET /movie/42 = %d: %s", rec.Code, rec.Body.String())
	}
	var refreshed struct {
		Title     string     `json:"title"`
		Tagline   string     `json:"tagline"`
		MediaInfo *mediaInfo `json:"mediaInfo"`
	}
	decodeBody(t, rec, &refreshed)
	if refreshed.Title != "Dune" || refreshed.Tagline != "Fear is the mind-killer" || refreshed.MediaInfo == nil || refreshed.MediaInfo.Status != 2 {
		t.Fatalf("unexpected refreshed movie: %+v", refreshed)
	}
	if metaCalls.Load() != 1 || tmdbCalls.Load() != 1 || stageCalls.Load() != 1 || submitCalls.Load() != 1 {
		t.Errorf("calls: meta=%d tmdb=%d stage=%d submit=%d, want 1 each", metaCalls.Load(), tmdbCalls.Load(), stageCalls.Load(), submitCalls.Load())
	}
}

func TestTMDBMultiSearch(t *testing.T) {
	var tmdbPaths []string
	_, h := newTestBridge(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") == "Bearer bad" {
			w.Write([]byte(`{"data":{"me":null}}`))
			return
		}
		w.Write([]byte(`{"data":{
			"me":{"id":"u1"},
			"t":[{"name":"Breaking Bad","facet":"SERIES","externalIds":[{"source":"tmdb","value":"1396"}],"episodesOwned":62,"episodesTotal":62}],
			"qp":[],"qa":[]
		}}`))
	}, func(w http.ResponseWriter, r *http.Request) {
		tmdbPaths = append(tmdbPaths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.RawQuery, "query=brad") {
			w.Write([]byte(`{"total_pages":1,"total_results":1,"results":[{"id":287,"media_type":"person","name":"Brad Pitt","profile_path":"/face.jpg","known_for_department":"Acting","known_for":[{"title":"Fight Club"}]}]}`))
			return
		}
		// Includes an adult movie and an empty person to verify both are skipped cleanly without shifting indexes.
		w.Write([]byte(`{"total_pages":3,"total_results":50,"results":[
			{"id":1396,"media_type":"tv","name":"Breaking Bad","overview":""},
			{"id":999,"media_type":"movie","title":"Adult Film","adult":true},
			{"id":287,"media_type":"person","name":"Brad Pitt","profile_path":"/face.jpg","known_for_department":"Acting","known_for":[{"title":"Fight Club"}]},
			{"id":1,"media_type":"person","name":"Nobody"},
			{"id":550,"media_type":"movie","title":"Fight Club","overview":"First rule"}
		]}`))
	}, "test-key", false)

	rec := doReq(t, h, http.MethodGet, "/api/v1/search?query=breaking&page=1", "good", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("search = %d: %s", rec.Code, rec.Body.String())
	}
	var pg page
	decodeBody(t, rec, &pg)
	if pg.TotalPages != 3 || pg.TotalResults != 50 || len(pg.Results) != 3 {
		t.Fatalf("page = %+v", pg)
	}
	if pg.Results[0].ID != 1396 || pg.Results[0].MediaType != "tv" || pg.Results[0].MediaInfo == nil || pg.Results[0].MediaInfo.Status != 5 {
		t.Errorf("result[0] = %+v, want owned Breaking Bad", pg.Results[0])
	}
	if pg.Results[1].ID != 287 || pg.Results[1].MediaType != "person" || pg.Results[1].PosterPath != "/face.jpg" || pg.Results[1].Overview != "Acting: Fight Club" {
		t.Errorf("result[1] = %+v, want Brad Pitt person card", pg.Results[1])
	}
	if pg.Results[2].ID != 550 || pg.Results[2].MediaType != "movie" || pg.Results[2].Title != "Fight Club" {
		t.Errorf("result[2] = %+v, want Fight Club", pg.Results[2])
	}
	if len(tmdbPaths) != 1 {
		t.Errorf("unexpected extra TMDB calls: %v", tmdbPaths)
	}

	// People-only search must still validate the Scryer API key.
	rec = doReq(t, h, http.MethodGet, "/api/v1/search?query=brad&page=1", "bad", "")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("people-only search with bad key = %d, want 401", rec.Code)
	}
}
