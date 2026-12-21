// Command write is the Write Service: it creates short URLs.
//
//	POST /urls  {"long_url": "...", "custom_alias": "opt", "expiration_date": "RFC3339, opt"}
//	  201 {"short_url", "short_code", "expires_at"?}   new mapping
//	  200 (same body)                                   hash strategy: this URL was already shortened
//	  400 invalid input · 409 alias taken · 503 no free code after retries
//	GET  /stats    code-generation counters for this strategy
//	GET  /healthz
//
// CODE_STRATEGY picks how codes are made:
//
//	counter (default): Redis INCRBY batching → scramble → base62 (7 chars)
//	hash:              SHA-256(url|expiry:salt) → base62 → HASH_LEN chars, with retry on collision
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"bitly/internal/shortcode"
	"bitly/internal/store"
)

var (
	aliasRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{3,32}$`)
	reserved = map[string]bool{"urls": true, "stats": true, "healthz": true}
)

const maxURLLen = 2048

type server struct {
	st         *store.Store
	strategy   string
	baseURL    string
	secret     uint64
	counter    *shortcode.Counter
	hashLen    int
	maxRetries int
	hostname   string
}

// redisIncr adapts go-redis to shortcode.Incrementer.
type redisIncr struct{ c *redis.Client }

func (r redisIncr) IncrBy(ctx context.Context, key string, n int64) (int64, error) {
	return r.c.IncrBy(ctx, key, n).Result()
}

func main() {
	ctx := context.Background()
	st, err := store.Open(ctx)
	if err != nil {
		log.Fatal(err)
	}
	secret, err := strconv.ParseUint(store.Env("CODE_SECRET", "73019284561"), 10, 64)
	if err != nil {
		log.Fatalf("CODE_SECRET: %v", err)
	}
	block, _ := strconv.ParseInt(store.Env("COUNTER_BLOCK", "1000"), 10, 64)
	hashLen, _ := strconv.Atoi(store.Env("HASH_LEN", "7"))
	retries, _ := strconv.Atoi(store.Env("HASH_MAX_RETRIES", "10"))
	hostname, _ := os.Hostname()

	s := &server{
		st:         st,
		strategy:   store.Env("CODE_STRATEGY", "counter"),
		baseURL:    store.Env("BASE_URL", "http://localhost:8000"),
		secret:     secret,
		counter:    &shortcode.Counter{Redis: redisIncr{st.Redis}, Key: "url:counter", Block: max(block, 1)},
		hashLen:    hashLen,
		maxRetries: retries,
		hostname:   hostname,
	}
	switch s.strategy {
	case "counter":
	case "hash":
		if hashLen < 1 || hashLen > 10 {
			log.Fatal("HASH_LEN must be between 1 and 10")
		}
	default:
		log.Fatalf("CODE_STRATEGY must be counter or hash, not %q", s.strategy)
	}
	log.Printf("code strategy: %s (hash_len=%d, counter_block=%d)", s.strategy, hashLen, block)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /urls", s.create)
	mux.HandleFunc("GET /stats", s.stats)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	store.Serve("write", mux)
}

type createReq struct {
	LongURL        string `json:"long_url"`
	CustomAlias    string `json:"custom_alias"`
	ExpirationDate string `json:"expiration_date"`
}

type createResp struct {
	ShortURL  string     `json:"short_url"`
	ShortCode string     `json:"short_code"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Deduped   bool       `json:"deduped,omitempty"`
}

type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return e.msg }

func (s *server) create(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Served-By", s.hostname)
	var req createReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	u, err := validate(req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	ctx := r.Context()
	status := http.StatusCreated
	switch {
	case u.IsCustom:
		err = s.insertAlias(ctx, u)
	case s.strategy == "hash":
		var deduped bool
		deduped, err = s.insertHashed(ctx, u)
		if deduped {
			status = http.StatusOK
		}
	default:
		err = s.insertCounted(ctx, u)
	}
	var he *httpError
	if errors.As(err, &he) {
		writeErr(w, he.status, he.msg)
		return
	}
	if err != nil {
		log.Printf("create %q: %v", u.LongURL, err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}

	if status == http.StatusCreated {
		s.incr(ctx, "generated")
		// Pre-warm the cache. This also overwrites any cached "not found"
		// marker for a custom alias that someone tried before it existed.
		if err := s.st.CacheSet(ctx, u); err != nil {
			log.Printf("cache warm %s: %v", u.Code, err)
		}
	}
	writeJSON(w, status, createResp{
		ShortURL:  s.baseURL + "/" + u.Code,
		ShortCode: u.Code,
		ExpiresAt: u.ExpiresAt,
		Deduped:   status == http.StatusOK,
	})
}

func validate(req createReq) (*store.URL, error) {
	if len(req.LongURL) == 0 || len(req.LongURL) > maxURLLen {
		return nil, fmt.Errorf("long_url is required and must be at most %d characters", maxURLLen)
	}
	p, err := url.ParseRequestURI(req.LongURL)
	if err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
		return nil, errors.New("long_url must be an absolute http or https URL")
	}
	u := &store.URL{LongURL: req.LongURL}

	if a := req.CustomAlias; a != "" {
		switch {
		case !aliasRe.MatchString(a):
			return nil, errors.New("custom_alias must be 3-32 characters from [A-Za-z0-9_-]")
		case len(a) == shortcode.CodeLen:
			// Generated codes are exactly 7 characters, so aliases live in a
			// separate namespace and can never collide with them.
			return nil, fmt.Errorf("custom_alias cannot be %d characters long (reserved for generated codes)", shortcode.CodeLen)
		case reserved[a]:
			return nil, fmt.Errorf("custom_alias %q is reserved", a)
		}
		u.Code, u.IsCustom = a, true
	}

	if req.ExpirationDate != "" {
		t, err := time.Parse(time.RFC3339, req.ExpirationDate)
		if err != nil {
			return nil, errors.New("expiration_date must be RFC 3339, e.g. 2027-01-01T00:00:00Z")
		}
		t = t.UTC().Truncate(time.Second)
		if !t.After(time.Now()) {
			return nil, errors.New("expiration_date must be in the future")
		}
		u.ExpiresAt = &t
	}
	return u, nil
}

func (s *server) insertAlias(ctx context.Context, u *store.URL) error {
	ok, err := s.st.Insert(ctx, *u)
	if err != nil {
		return err
	}
	if !ok {
		return &httpError{http.StatusConflict, fmt.Sprintf("custom_alias %q is already taken", u.Code)}
	}
	return nil
}

// insertCounted is the counter strategy. The values are unique, so the insert
// can only conflict if something is broken (for example, the Redis counter
// was reset). The primary key catches that, and the next value is tried.
func (s *server) insertCounted(ctx context.Context, u *store.URL) error {
	for attempt := 0; attempt < 3; attempt++ {
		n, err := s.counter.Next(ctx)
		if err != nil {
			return err
		}
		code, err := shortcode.FromCounter(n, s.secret)
		if err != nil {
			return err
		}
		u.Code = code
		ok, err := s.st.Insert(ctx, *u)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		log.Printf("counter %d → %s already exists; was the Redis counter reset?", n, code)
		s.incr(ctx, "collisions")
		s.incr(ctx, "retries")
	}
	return &httpError{http.StatusServiceUnavailable, "could not allocate a unique code"}
}

// insertHashed is the hash strategy. The same (long_url, expiry) always hashes
// to the same code first, so a repeat request finds its own row and gets the
// existing code back (deduped). A row with a different URL is a real collision
// from truncating the hash: try again with salt+1.
func (s *server) insertHashed(ctx context.Context, u *store.URL) (deduped bool, err error) {
	input := u.LongURL + "|"
	if u.ExpiresAt != nil {
		input += strconv.FormatInt(u.ExpiresAt.Unix(), 10)
	}
	for salt := 0; salt <= s.maxRetries; salt++ {
		if salt > 0 {
			s.incr(ctx, "retries")
		}
		u.Code = shortcode.HashCode(input, salt, s.hashLen)
		ok, err := s.st.Insert(ctx, *u)
		if err != nil {
			return false, err
		}
		if ok {
			return false, nil
		}
		existing, err := s.st.Get(ctx, u.Code)
		if err != nil {
			return false, err
		}
		if existing != nil && !existing.IsCustom && existing.LongURL == u.LongURL && sameTime(existing.ExpiresAt, u.ExpiresAt) {
			s.incr(ctx, "deduped")
			return true, nil
		}
		s.incr(ctx, "collisions")
	}
	return false, &httpError{http.StatusServiceUnavailable,
		fmt.Sprintf("no free %d-character code after %d retries; the code space is too full", s.hashLen, s.maxRetries)}
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func (s *server) statKey(name string) string { return "stats:" + s.strategy + ":" + name }

func (s *server) incr(ctx context.Context, name string) {
	if err := s.st.Redis.Incr(ctx, s.statKey(name)).Err(); err != nil {
		log.Printf("stats %s: %v", name, err)
	}
}

func (s *server) stats(w http.ResponseWriter, r *http.Request) {
	names := []string{"generated", "collisions", "retries", "deduped"}
	keys := make([]string, len(names))
	for i, n := range names {
		keys[i] = s.statKey(n)
	}
	vals, err := s.st.Redis.MGet(r.Context(), keys...).Result()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := map[string]any{"strategy": s.strategy, "served_by": s.hostname}
	for i, n := range names {
		v, _ := vals[i].(string)
		c, _ := strconv.ParseInt(v, 10, 64)
		out[n] = c
	}
	if s.strategy == "hash" {
		out["hash_len"] = s.hashLen
	} else {
		cur, _ := s.st.Redis.Get(r.Context(), "url:counter").Int64()
		out["redis_counter"] = cur
		out["counter_block"] = s.counter.Block
	}
	writeJSON(w, http.StatusOK, out)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
