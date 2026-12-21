// Command precompute is the article's "precompute on a cron" worker.
//
// Every INTERVAL it reads the top 1000 videos for each window straight off
// the per-window aggregate tables' (bucket, views DESC) indexes and writes
// them to Redis, so the API never touches Postgres on the read path.
//
// For each window it caches two buckets: "previous" (last complete tumbling
// bucket, the article's semantics) and "current" (in progress, for demos).
// Entries carry a TTL of a couple of hours so the API can keep serving stale
// results if this worker falls behind or stops.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"topk/internal/topk"
)

type worker struct {
	pg  *pgxpool.Pool
	rdb *redis.Client
	ttl time.Duration
}

func main() {
	interval := topk.EnvDuration("INTERVAL", 30*time.Second)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pg, err := pgxpool.New(ctx, topk.Env("PG_DSN", "postgres://topk:topk@localhost:5432/topk"))
	if err != nil {
		log.Fatalf("postgres: %v", err)
	}
	defer pg.Close()
	w := &worker{
		pg:  pg,
		rdb: redis.NewClient(&redis.Options{Addr: topk.Env("REDIS_ADDR", "localhost:6379")}),
		ttl: topk.EnvDuration("CACHE_TTL", 2*time.Hour),
	}

	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		start := time.Now()
		if err := w.run(ctx); err != nil {
			log.Printf("precompute failed (cache keeps serving previous results): %v", err)
		} else {
			log.Printf("precomputed all windows in %s", time.Since(start).Round(time.Millisecond))
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (w *worker) run(ctx context.Context) error {
	now := time.Now().UTC()
	for _, win := range []string{"hour", "day", "month"} {
		buckets := map[string]time.Time{
			"current":  topk.BucketStart(win, now),
			"previous": topk.PreviousBucketStart(win, now),
		}
		for which, start := range buckets {
			items, err := w.query(ctx,
				fmt.Sprintf(`SELECT video_id, views FROM %s WHERE bucket = $1::timestamp
				             ORDER BY views DESC, video_id LIMIT %d`, topk.TableFor(win), topk.MaxK),
				start.Format(topk.PGTimestamp))
			if err != nil {
				return fmt.Errorf("%s/%s: %w", win, which, err)
			}
			if err := w.store(ctx, win, start.Format(time.RFC3339), items, which); err != nil {
				return err
			}
		}
	}
	items, err := w.query(ctx, fmt.Sprintf(
		`SELECT video_id, views FROM video_views_all ORDER BY views DESC, video_id LIMIT %d`, topk.MaxK))
	if err != nil {
		return fmt.Errorf("all: %w", err)
	}
	// All-time has a single bucket; both pointers name it.
	return w.store(ctx, "all", "all", items, "current", "previous")
}

func (w *worker) query(ctx context.Context, sql string, args ...any) ([]topk.Item, error) {
	rows, err := w.pg.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]topk.Item, 0, topk.MaxK)
	for rows.Next() {
		var it topk.Item
		if err := rows.Scan(&it.VideoID, &it.Views); err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

// store writes the entry and repoints the given pointers at it atomically.
func (w *worker) store(ctx context.Context, window, bucket string, items []topk.Item, pointers ...string) error {
	data, err := json.Marshal(topk.Entry{
		Window: window, BucketStart: bucket, ComputedAt: time.Now().UTC(), Items: items,
	})
	if err != nil {
		return err
	}
	key := topk.DataKey(window, bucket)
	_, err = w.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Set(ctx, key, data, w.ttl)
		for _, which := range pointers {
			p.Set(ctx, topk.PointerKey(window, which), key, w.ttl)
		}
		return nil
	})
	return err
}
