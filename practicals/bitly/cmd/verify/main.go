// Command verify runs end-to-end checks against the running stack:
//
//	docker compose run --rm verify
//
// API_URL goes through the nginx gateway. HASH_URL is the optional
// write-hash service (`docker compose --profile hash up -d`); its checks are
// skipped if it isn't running.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"bitly/internal/store"
)

var (
	apiURL  = store.Env("API_URL", "http://localhost:8000")
	hashURL = store.Env("HASH_URL", "")
	rdb     = redis.NewClient(&redis.Options{Addr: store.Env("REDIS_ADDR", "localhost:6379")})
	client  = &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     &http.Transport{MaxIdleConnsPerHost: 64},
	}
	failures int
	run      = rand.Uint32()
)

func check(ok bool, format string, args ...any) {
	mark := "PASS"
	if !ok {
		mark = "FAIL"
		failures++
	}
	fmt.Printf("  [%s] %s\n", mark, fmt.Sprintf(format, args...))
}

type created struct {
	ShortURL  string `json:"short_url"`
	ShortCode string `json:"short_code"`
	Deduped   bool   `json:"deduped"`
	Error     string `json:"error"`
}

func create(base string, body map[string]string) (int, created) {
	b, _ := json.Marshal(body)
	resp, err := client.Post(base+"/urls", "application/json", bytes.NewReader(b))
	if err != nil {
		return 0, created{Error: err.Error()}
	}
	defer resp.Body.Close()
	var c created
	_ = json.NewDecoder(resp.Body).Decode(&c)
	return resp.StatusCode, c
}

func resolve(code string) (status int, location, cache string) {
	resp, err := client.Get(apiURL + "/" + code)
	if err != nil {
		return 0, err.Error(), ""
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode, resp.Header.Get("Location"), resp.Header.Get("X-Cache")
}

func stats(base string) map[string]any {
	resp, err := client.Get(base + "/stats")
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return m
}

// parallelCreate makes n distinct long URLs concurrently and checks that
// every code is unique and resolves to its own URL.
func parallelCreate(base, label string, n int) {
	type res struct {
		long string
		code string
		st   int
	}
	results := make([]res, n)
	var wg sync.WaitGroup
	sem := make(chan struct{}, 50)
	start := time.Now()
	for i := range n {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			long := fmt.Sprintf("https://example.com/%s/%d/%d", label, run, i)
			st, c := create(base, map[string]string{"long_url": long})
			results[i] = res{long, c.ShortCode, st}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)

	codes := map[string]string{}
	bad, wrong := 0, 0
	for _, r := range results {
		if r.st != http.StatusCreated {
			bad++
			continue
		}
		if prev, dup := codes[r.code]; dup && prev != r.long {
			wrong++
		}
		codes[r.code] = r.long
	}
	check(bad == 0, "%s: %d/%d parallel creates returned 201 (%v, %.0f req/s)", label, n-bad, n, elapsed.Round(time.Millisecond), float64(n)/elapsed.Seconds())
	check(len(codes) == n-bad && wrong == 0, "%s: %d unique codes for %d distinct URLs", label, len(codes), n-bad)

	mismatch := 0
	for code, long := range codes {
		if st, loc, _ := resolve(code); st != http.StatusFound || loc != long {
			mismatch++
		}
	}
	check(mismatch == 0, "%s: every code redirects to its own long URL (%d mismatches)", label, mismatch)
}

func latency(code string) {
	ctx := context.Background()
	const n = 200
	measure := func(flush bool) []time.Duration {
		d := make([]time.Duration, 0, n)
		for range n {
			if flush {
				rdb.Del(ctx, store.CacheKey(code))
			}
			t := time.Now()
			resolve(code)
			d = append(d, time.Since(t))
		}
		sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
		return d
	}
	resolve(code) // warm
	hit := measure(false)
	miss := measure(true)
	p := func(d []time.Duration, q float64) time.Duration {
		return d[int(q*float64(len(d)-1))].Round(10 * time.Microsecond)
	}
	fmt.Printf("  redirect latency over %d requests through nginx:\n", n)
	fmt.Printf("    cache HIT  (Redis)          p50 %-8v p99 %v\n", p(hit, .5), p(hit, .99))
	fmt.Printf("    cache MISS (Postgres + SET) p50 %-8v p99 %v\n", p(miss, .5), p(miss, .99))
}

func main() {
	fmt.Printf("verify: API_URL=%s HASH_URL=%s run=%d\n\n", apiURL, hashURL, run)

	fmt.Println("1. create and redirect")
	long := fmt.Sprintf("https://www.hellointerview.com/learn/system-design?run=%d", run)
	st, c := create(apiURL, map[string]string{"long_url": long})
	check(st == http.StatusCreated && len(c.ShortCode) == 7, "POST /urls → %d, code %q (7 chars)", st, c.ShortCode)
	rs, loc, cache := resolve(c.ShortCode)
	check(rs == http.StatusFound && loc == long, "GET /%s → %d Location %s", c.ShortCode, rs, loc)
	check(cache == "HIT", "first read is a cache HIT (the write pre-warmed the cache): X-Cache=%s", cache)
	code := c.ShortCode

	fmt.Println("2. validation")
	st, _ = create(apiURL, map[string]string{"long_url": "ftp://nope"})
	check(st == http.StatusBadRequest, "non-http URL → %d", st)
	st, _ = create(apiURL, map[string]string{"long_url": "https://x.com", "custom_alias": "abcdefg"})
	check(st == http.StatusBadRequest, "7-char alias (generated-code namespace) → %d", st)
	st, _ = create(apiURL, map[string]string{"long_url": "https://x.com", "expiration_date": "2001-01-01T00:00:00Z"})
	check(st == http.StatusBadRequest, "expiration in the past → %d", st)

	fmt.Println("3. custom alias")
	alias := fmt.Sprintf("hi-%d", run)
	rs, _, _ = resolve(alias) // caches a "not found" marker
	check(rs == http.StatusNotFound, "alias %s before creation → %d", alias, rs)
	st, c = create(apiURL, map[string]string{"long_url": "https://example.com/alias", "custom_alias": alias})
	check(st == http.StatusCreated && c.ShortCode == alias, "create alias → %d %s", st, c.ShortCode)
	rs, loc, _ = resolve(alias)
	check(rs == http.StatusFound && loc == "https://example.com/alias", "alias resolves right away; the negative cache entry was overwritten → %d", rs)
	st, _ = create(apiURL, map[string]string{"long_url": "https://example.com/other", "custom_alias": alias})
	check(st == http.StatusConflict, "duplicate alias → %d", st)

	fmt.Println("4. expiration")
	exp := time.Now().Add(3 * time.Second).UTC().Format(time.RFC3339)
	st, c = create(apiURL, map[string]string{"long_url": "https://example.com/soon", "expiration_date": exp})
	check(st == http.StatusCreated, "create expiring link (%s) → %d", exp, st)
	rs, _, _ = resolve(c.ShortCode)
	check(rs == http.StatusFound, "before expiry → %d", rs)
	time.Sleep(4500 * time.Millisecond)
	rs, _, cache = resolve(c.ShortCode)
	check(rs == http.StatusGone, "after expiry → %d (X-Cache=%s; the cache TTL was capped at expiry)", rs, cache)

	fmt.Println("5. unknown code")
	rs, _, cache = resolve("nOpE" + fmt.Sprint(run))
	check(rs == http.StatusNotFound && cache == "MISS", "first lookup → %d %s", rs, cache)
	rs, _, cache = resolve("nOpE" + fmt.Sprint(run))
	check(rs == http.StatusNotFound && cache == "HIT", "second lookup served from the negative cache → %d %s", rs, cache)

	fmt.Println("6. counter strategy under concurrency")
	parallelCreate(apiURL, "counter", 200)
	fmt.Printf("  /stats: %v\n", stats(apiURL))

	fmt.Println("7. cache vs database")
	latency(code)

	fmt.Println("8. hash strategy")
	if hashURL == "" {
		fmt.Println("  skipped (HASH_URL not set)")
	} else if _, err := client.Get(hashURL + "/healthz"); err != nil {
		fmt.Println("  skipped: write-hash isn't running (docker compose --profile hash up -d)")
	} else {
		dup := fmt.Sprintf("https://example.com/dedupe/%d", run)
		st1, c1 := create(hashURL, map[string]string{"long_url": dup})
		st2, c2 := create(hashURL, map[string]string{"long_url": dup})
		check(st1 == http.StatusCreated && st2 == http.StatusOK && c1.ShortCode == c2.ShortCode,
			"same long URL twice → %d %s, then %d %s (deduped)", st1, c1.ShortCode, st2, c2.ShortCode)
		parallelCreate(hashURL, "hash", 2000)
		s := stats(hashURL)
		fmt.Printf("  /stats: %v\n", s)
		col, _ := s["collisions"].(float64)
		check(col > 0, "the truncated hash collided %v times and every collision was retried with a new salt", col)
	}

	fmt.Println()
	if failures > 0 {
		fmt.Printf("%d check(s) FAILED\n", failures)
		os.Exit(1)
	}
	fmt.Println("all checks passed")
}
