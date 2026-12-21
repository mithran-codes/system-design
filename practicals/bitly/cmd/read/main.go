// Command read is the Read Service: it resolves short codes.
//
//	GET /{code}  302 Location: <long_url>   (302, not 301, so browsers keep asking us:
//	                                         links can expire or change, and clicks stay countable)
//	             404 unknown code · 410 Gone if expired
//	GET /healthz
//
// It does cache-aside on Redis: try the cache, fall back to Postgres on a
// miss, then fill the cache. X-Cache: HIT|MISS shows which path served the request.
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"regexp"
	"time"

	"bitly/internal/store"
)

var codeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

type server struct {
	st       *store.Store
	hostname string
}

func main() {
	st, err := store.Open(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	hostname, _ := os.Hostname()
	s := &server{st: st, hostname: hostname}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /{code}", s.redirect)
	store.Serve("read", mux)
}

func (s *server) redirect(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Served-By", s.hostname)
	// Keep browsers and shared caches from storing the redirect.
	w.Header().Set("Cache-Control", "private, max-age=0")
	code := r.PathValue("code")
	if !codeRe.MatchString(code) {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()

	u, hit, err := s.st.CacheGet(ctx, code)
	if err != nil {
		// Redis down or a bad entry: degrade to Postgres rather than fail
		// (availability over consistency).
		log.Printf("cache get %s: %v", code, err)
	}
	if hit {
		w.Header().Set("X-Cache", "HIT")
	} else {
		w.Header().Set("X-Cache", "MISS")
		u, err = s.st.Get(ctx, code)
		if err != nil {
			log.Printf("db get %s: %v", code, err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if u == nil {
			_ = s.st.CacheSetNotFound(ctx, code)
		} else if err := s.st.CacheSet(ctx, u); err != nil {
			log.Printf("cache set %s: %v", code, err)
		}
	}

	switch {
	case u == nil:
		http.NotFound(w, r)
	case u.Expired(time.Now()):
		http.Error(w, "this link has expired", http.StatusGone)
	default:
		http.Redirect(w, r, u.LongURL, http.StatusFound)
	}
}
