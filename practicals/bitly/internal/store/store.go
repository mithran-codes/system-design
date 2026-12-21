// Package store holds the Postgres table (source of truth) and the Redis
// cache-aside layer in front of it.
package store

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

// URL is one row of the urls table.
type URL struct {
	Code      string
	LongURL   string
	IsCustom  bool
	ExpiresAt *time.Time // nil = never expires
}

// Expired reports whether u has expired at now.
func (u *URL) Expired(now time.Time) bool {
	return u.ExpiresAt != nil && !now.Before(*u.ExpiresAt)
}

const (
	// MaxCacheTTL caps how long a mapping stays in Redis. The real TTL is
	// min(MaxCacheTTL, time until the link expires).
	MaxCacheTTL = time.Hour
	// NegativeTTL is how long a "no such code" answer is cached, so repeated
	// lookups of a bad code don't all reach Postgres.
	NegativeTTL = 60 * time.Second
	notFound    = "N"
)

// CacheKey is the Redis key for a short code.
func CacheKey(code string) string { return "url:" + code }

// Store wraps the Postgres pool and the Redis client.
type Store struct {
	PG    *pgxpool.Pool
	Redis *redis.Client
}

// Env returns the environment variable k, or def if it's unset.
func Env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// Open connects to Postgres (PG_DSN) and Redis (REDIS_ADDR).
func Open(ctx context.Context) (*Store, error) {
	pg, err := pgxpool.New(ctx, Env("PG_DSN", "postgres://bitly:bitly@localhost:5432/bitly"))
	if err != nil {
		return nil, err
	}
	rdb := redis.NewClient(&redis.Options{Addr: Env("REDIS_ADDR", "localhost:6379")})
	return &Store{PG: pg, Redis: rdb}, nil
}

// Insert adds u. It returns false, without an error, if the short code is
// already taken. The primary key is the final safety net for uniqueness.
func (s *Store) Insert(ctx context.Context, u URL) (bool, error) {
	tag, err := s.PG.Exec(ctx,
		`INSERT INTO urls (short_code, long_url, is_custom, expires_at)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (short_code) DO NOTHING`,
		u.Code, u.LongURL, u.IsCustom, u.ExpiresAt)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// Get reads a code from Postgres. It returns nil, nil if the code isn't there.
func (s *Store) Get(ctx context.Context, code string) (*URL, error) {
	u := URL{Code: code}
	err := s.PG.QueryRow(ctx,
		`SELECT long_url, is_custom, expires_at FROM urls WHERE short_code = $1`, code,
	).Scan(&u.LongURL, &u.IsCustom, &u.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// CacheSet writes u to Redis as "<expires_unix or 0>|<long_url>".
// The TTL never outlives the link, so an expired link drops out of the cache.
// A link that has already expired is cached for MaxCacheTTL, since it stays
// expired (410) and readers check the expiry anyway.
func (s *Store) CacheSet(ctx context.Context, u *URL) error {
	ttl := MaxCacheTTL
	exp := int64(0)
	if u.ExpiresAt != nil {
		exp = u.ExpiresAt.Unix()
		if left := time.Until(*u.ExpiresAt); left > 0 && left < ttl {
			ttl = left
		}
	}
	val := strconv.FormatInt(exp, 10) + "|" + u.LongURL
	return s.Redis.Set(ctx, CacheKey(u.Code), val, ttl).Err()
}

// CacheSetNotFound caches a negative answer for NegativeTTL.
func (s *Store) CacheSetNotFound(ctx context.Context, code string) error {
	return s.Redis.Set(ctx, CacheKey(code), notFound, NegativeTTL).Err()
}

// CacheGet looks up a code in Redis.
//
//	hit=false             → not in the cache, so ask Postgres
//	hit=true, u == nil    → cached "does not exist"
//	hit=true, u != nil    → cached mapping
func (s *Store) CacheGet(ctx context.Context, code string) (u *URL, hit bool, err error) {
	val, err := s.Redis.Get(ctx, CacheKey(code)).Result()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if val == notFound {
		return nil, true, nil
	}
	expStr, long, ok := strings.Cut(val, "|")
	exp, perr := strconv.ParseInt(expStr, 10, 64)
	if !ok || perr != nil {
		return nil, false, errors.New("malformed cache entry for " + code)
	}
	u = &URL{Code: code, LongURL: long}
	if exp != 0 {
		t := time.Unix(exp, 0)
		u.ExpiresAt = &t
	}
	return u, true, nil
}
