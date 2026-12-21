// Command api is the Top-K service:
//
//	GET /views/top-k?window={hour|day|month|all}&k={1..1000}[&bucket=previous|current]
//	  -> [{"videoId": "...", "views": N}, ...]
//
// It only ever reads precomputed results from Redis (two GETs), which keeps
// reads in the low milliseconds. If nothing is cached it returns 503 rather
// than falling back to an expensive Postgres scan, per the article.
//
// Response headers: X-Bucket-Start (which tumbling bucket was served),
// X-Computed-At (cache freshness) and X-Served-By (which replica answered).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"topk/internal/topk"
)

type server struct {
	rdb      *redis.Client
	hostname string
}

func main() {
	hostname, _ := os.Hostname()
	s := &server{
		rdb:      redis.NewClient(&redis.Options{Addr: topk.Env("REDIS_ADDR", "localhost:6379")}),
		hostname: hostname,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /views/top-k", s.topK)
	mux.HandleFunc("GET /health", s.health)

	srv := &http.Server{
		Addr:              topk.Env("LISTEN_ADDR", ":8080"),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	log.Printf("api listening on %s", srv.Addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func (s *server) topK(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	window := q.Get("window")
	if !topk.ValidWindow(window) {
		httpError(w, http.StatusBadRequest, "window must be one of hour, day, month, all")
		return
	}
	k := 10
	if v := q.Get("k"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > topk.MaxK {
			httpError(w, http.StatusBadRequest, "k must be an integer in [1, 1000]")
			return
		}
		k = n
	}
	which := q.Get("bucket")
	if which == "" {
		which = "previous"
	}
	if which != "previous" && which != "current" {
		httpError(w, http.StatusBadRequest, "bucket must be previous or current")
		return
	}

	ctx := r.Context()
	dataKey, err := s.rdb.Get(ctx, topk.PointerKey(window, which)).Result()
	var raw []byte
	if err == nil {
		raw, err = s.rdb.Get(ctx, dataKey).Bytes()
	}
	if errors.Is(err, redis.Nil) {
		httpError(w, http.StatusServiceUnavailable, "top-k not precomputed yet for this window")
		return
	}
	if err != nil {
		httpError(w, http.StatusInternalServerError, "cache error: "+err.Error())
		return
	}
	var e topk.Entry
	if err := json.Unmarshal(raw, &e); err != nil {
		httpError(w, http.StatusInternalServerError, "corrupt cache entry")
		return
	}
	if len(e.Items) > k {
		e.Items = e.Items[:k]
	}

	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Bucket-Start", e.BucketStart)
	h.Set("X-Computed-At", e.ComputedAt.Format(time.RFC3339))
	h.Set("X-Served-By", s.hostname)
	_ = json.NewEncoder(w).Encode(e.Items)
}

func (s *server) health(w http.ResponseWriter, r *http.Request) {
	if err := s.rdb.Ping(r.Context()).Err(); err != nil {
		httpError(w, http.StatusServiceUnavailable, "redis: "+err.Error())
		return
	}
	w.Header().Set("X-Served-By", s.hostname)
	_, _ = w.Write([]byte("ok\n"))
}

func httpError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
