// scryer-wholphin-bridge serves the slice of the Seerr API that Wholphin uses, backed by Scryer.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultTMDBBaseURL  = "https://api.themoviedb.org/3"
	defaultCacheTTL     = 7 * 24 * time.Hour
	defaultMetaCacheTTL = 15 * time.Minute
	defaultCacheMax     = 10000
	defaultMetaCacheMax = 2000
	tmdbConcurrency     = 8
)

type bridge struct {
	scryerURL       string
	scryerPublicURL string
	tmdbBaseURL     string
	tmdbKey         string
	dryRun          bool
	client          *http.Client
	cache           *ttlCache
	metaCache       *ttlCache
	tmdbSem         chan struct{}
	bgCtx           context.Context
	bgCancel        context.CancelFunc
	bgWG            sync.WaitGroup
}

func newBridge(scryerURL, scryerPublicURL, tmdbKey string, dryRun bool) *bridge {
	scryerURL = strings.TrimRight(strings.TrimSpace(scryerURL), "/")
	scryerPublicURL = strings.TrimRight(strings.TrimSpace(scryerPublicURL), "/")
	if scryerPublicURL == "" {
		scryerPublicURL = scryerURL
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &bridge{
		scryerURL:       scryerURL,
		scryerPublicURL: scryerPublicURL,
		tmdbBaseURL:     defaultTMDBBaseURL,
		tmdbKey:         strings.TrimSpace(tmdbKey),
		dryRun:          dryRun,
		client:          &http.Client{Timeout: 30 * time.Second},
		cache:           newTTLCache(defaultCacheTTL, defaultCacheMax),
		metaCache:       newTTLCache(defaultMetaCacheTTL, defaultMetaCacheMax),
		tmdbSem:         make(chan struct{}, tmdbConcurrency),
		bgCtx:           bgCtx,
		bgCancel:        bgCancel,
	}
}

func (b *bridge) close() {
	b.bgCancel()
	b.bgWG.Wait()
}

func main() {
	b := newBridge(
		os.Getenv("SCRYER_URL"),
		os.Getenv("SCRYER_PUBLIC_URL"),
		os.Getenv("TMDB_API_KEY"),
		strings.TrimSpace(os.Getenv("BRIDGE_DRY_RUN")) == "1",
	)
	if b.scryerURL == "" {
		log.Fatal("SCRYER_URL is required")
	}
	addr := strings.TrimSpace(os.Getenv("LISTEN_ADDR"))
	if addr == "" {
		addr = ":5055"
	}
	if b.dryRun {
		log.Print("BRIDGE_DRY_RUN=1: requests are only previewed/logged, nothing is modified in Scryer")
	}
	if b.tmdbKey == "" {
		log.Print("TMDB_API_KEY not set: genre rows, Discover filters, Recommended, actor pages, detail extras, and list overviews/backdrops disabled")
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           logged(b.routes()),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}()

	log.Printf("listening on %s, scryer %s", addr, b.scryerURL)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		b.close()
		log.Fatal(err)
	}
	b.close()
}

func (b *bridge) routes() *http.ServeMux {
	m := http.NewServeMux()
	const v1 = "/api/v1"
	m.HandleFunc("GET /healthz", healthz)

	m.Handle("GET "+v1+"/auth/me", b.api(b.authMe))
	m.HandleFunc("GET "+v1+"/settings/public", settingsPublic)
	m.Handle("GET "+v1+"/search", b.api(b.search))

	m.Handle("GET "+v1+"/discover/trending", b.api(b.discover("", `sectionId:"trending_now"`)))
	m.Handle("GET "+v1+"/discover/movies", b.api(b.tmdbDiscover("movie", b.discover("", `sectionId:"popular_movies"`))))
	m.Handle("GET "+v1+"/discover/tv", b.api(b.tmdbDiscover("tv", b.discover("", `sectionId:"popular_series"`))))
	// Scryer's upcoming sections are tiny and there's none for movies, so add the titles it tags as unreleased.
	const unreleased = `statusTags:["Announced","Upcoming"], includeUnresolved:true, sort:RELEASE_DATE`
	m.Handle("GET "+v1+"/discover/tv/upcoming", b.api(b.discover("tv", `sectionId:"upcoming_series"`, `sectionId:"upcoming_next_season"`, unreleased)))
	m.Handle("GET "+v1+"/discover/movies/upcoming", b.api(b.discover("movie", unreleased)))
	m.Handle("GET "+v1+"/discover/genreslider/movie", b.api(b.genreSlider("movie")))
	m.Handle("GET "+v1+"/discover/genreslider/tv", b.api(b.genreSlider("tv")))
	m.Handle("GET "+v1+"/watchproviders/{kind}", b.api(b.watchProviders))
	m.Handle("GET "+v1+"/person/{id}/combined_credits", b.api(b.personCredits))

	m.Handle("GET "+v1+"/movie/{id}", b.api(b.movieDetails))
	m.Handle("GET "+v1+"/tv/{id}", b.api(b.tvDetails))
	for _, k := range []string{"movie", "tv"} {
		m.Handle("GET "+v1+"/"+k+"/{id}/ratings", b.api(b.ratings(k)))
		m.Handle("GET "+v1+"/"+k+"/{id}/similar", b.api(b.similar(k)))
		m.Handle("GET "+v1+"/"+k+"/{id}/recommendations", b.api(b.recommendations(k)))
	}

	m.Handle("GET "+v1+"/request", b.api(b.listRequests))
	m.Handle("POST "+v1+"/request", b.api(b.createRequest))
	m.Handle("PUT "+v1+"/request/{id}", b.api(b.updateRequest))
	m.Handle("DELETE "+v1+"/request/{id}", b.api(b.deleteRequest))

	m.HandleFunc("GET /imageproxy/tmdb/t/p/{size}/images/media/{hash}", b.imageProxy)
	m.HandleFunc("GET /imageproxy/tmdb/t/p/{size}/{file}", tmdbImage)
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		log.Printf("unhandled: %s %s", r.Method, r.URL.Path)
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "not implemented by scryer-wholphin-bridge"})
	})
	return m
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(c int) { w.code = c; w.ResponseWriter.WriteHeader(c) }

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// logged prints one line per request. The API key is never logged.
func logged(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, sw := time.Now(), &statusWriter{w, http.StatusOK}
		h.ServeHTTP(sw, r)
		log.Printf("%s %s %d %s", r.Method, r.URL.RequestURI(), sw.code, time.Since(start).Round(time.Millisecond))
	})
}
