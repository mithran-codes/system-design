// Command verify checks that the pipeline's counts are exact.
//
//  1. Table consistency: inside one REPEATABLE READ snapshot, every row of
//     video_views_{hour,day,month,all} must equal SUM(views) over the raw
//     per-minute rows Flink wrote. This proves the delta trigger is exact,
//     including after Flink replays (which re-upsert the same minute rows).
//  2. API vs DB: for every window, the counts the API serves must match a
//     direct GROUP BY over video_views_minute. This is strict for settled
//     buckets (previous bucket, closed long enough for late data to land);
//     for still-moving buckets the cache is allowed to lag, so a difference
//     is reported but does not fail.
//
// Exits non-zero if any strict check fails.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"topk/internal/topk"
)

// settle is how long after a bucket ends before its counts are final:
// 1-minute Flink window + 30s watermark + sink flush, with headroom.
const settle = 2 * time.Minute

func main() {
	ctx := context.Background()
	apiURL := topk.Env("API_URL", "http://localhost:8000")
	k := topk.EnvInt("K", 20)

	pg, err := pgxpool.New(ctx, topk.Env("PG_DSN", "postgres://topk:topk@localhost:5432/topk"))
	if err != nil {
		log.Fatalf("postgres: %v", err)
	}
	defer pg.Close()

	failures := 0

	fmt.Println("== 1. aggregate tables vs raw minute rows (single snapshot)")
	n, err := checkTables(ctx, pg)
	if err != nil {
		log.Fatalf("table check: %v", err)
	}
	failures += n

	fmt.Printf("\n== 2. API (%s) vs direct SQL, k=%d\n", apiURL, k)
	for _, window := range topk.Windows {
		for _, which := range []string{"previous", "current"} {
			if window == "all" && which == "current" {
				continue // same bucket as "previous"
			}
			n, err := checkAPI(ctx, pg, apiURL, window, which, k)
			if err != nil {
				fmt.Printf("  FAIL %-5s %-8s %v\n", window, which, err)
				failures++
				continue
			}
			failures += n
		}
	}

	if failures > 0 {
		fmt.Printf("\n%d check(s) failed\n", failures)
		os.Exit(1)
	}
	fmt.Println("\nall strict checks passed")
}

func checkTables(ctx context.Context, pg *pgxpool.Pool) (int, error) {
	tx, err := pg.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	var rawRows int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM video_views_minute`).Scan(&rawRows); err != nil {
		return 0, err
	}
	fmt.Printf("  video_views_minute rows: %d\n", rawRows)

	failures := 0
	for _, window := range topk.Windows {
		var sql string
		if window == "all" {
			sql = `WITH raw AS (SELECT video_id, SUM(views) AS v FROM video_views_minute GROUP BY 1)
			       SELECT count(*) FROM raw
			       FULL OUTER JOIN video_views_all a USING (video_id)
			       WHERE raw.v IS DISTINCT FROM a.views`
		} else {
			sql = fmt.Sprintf(`WITH raw AS (SELECT video_id, date_trunc('%[1]s', minute) AS bucket, SUM(views) AS v
			                                FROM video_views_minute GROUP BY 1, 2)
			       SELECT count(*) FROM raw
			       FULL OUTER JOIN %[2]s a USING (video_id, bucket)
			       WHERE raw.v IS DISTINCT FROM a.views`, window, topk.TableFor(window))
		}
		var mismatches int64
		if err := tx.QueryRow(ctx, sql).Scan(&mismatches); err != nil {
			return failures, fmt.Errorf("%s: %w", window, err)
		}
		status := "ok  "
		if mismatches > 0 {
			status = "FAIL"
			failures++
		}
		fmt.Printf("  %s %-20s %d mismatched rows\n", status, topk.TableFor(window), mismatches)
	}
	return failures, nil
}

func checkAPI(ctx context.Context, pg *pgxpool.Pool, apiURL, window, which string, k int) (int, error) {
	resp, err := http.Get(fmt.Sprintf("%s/views/top-k?window=%s&k=%d&bucket=%s", apiURL, window, k, which))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var items []topk.Item
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return 0, err
	}
	bucket := resp.Header.Get("X-Bucket-Start")
	computedAt, _ := time.Parse(time.RFC3339, resp.Header.Get("X-Computed-At"))

	// Build the WHERE clause for the bucket's raw minute rows.
	where, args := "TRUE", []any{}
	strict := false
	if window != "all" {
		start, err := time.Parse(time.RFC3339, bucket)
		if err != nil {
			return 0, fmt.Errorf("bad X-Bucket-Start %q", bucket)
		}
		end := topk.BucketEnd(window, start)
		where = "minute >= $1::timestamp AND minute < $2::timestamp"
		args = []any{start.Format(topk.PGTimestamp), end.Format(topk.PGTimestamp)}
		strict = which == "previous" && computedAt.After(end.Add(settle))
	}

	// DB's own top-k counts for the bucket.
	rows, err := pg.Query(ctx, fmt.Sprintf(
		`SELECT SUM(views) FROM video_views_minute WHERE %s GROUP BY video_id ORDER BY 1 DESC LIMIT %d`, where, k), args...)
	if err != nil {
		return 0, err
	}
	dbTop, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}

	// DB counts for exactly the videos the API returned.
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.VideoID
	}
	rows, err = pg.Query(ctx, fmt.Sprintf(
		`SELECT video_id, SUM(views) FROM video_views_minute WHERE %s AND video_id = ANY($%d) GROUP BY 1`,
		where, len(args)+1), append(args, ids)...)
	if err != nil {
		return 0, err
	}
	dbByID := map[string]int64{}
	var id string
	var v int64
	if _, err := pgx.ForEachRow(rows, []any{&id, &v}, func() error { dbByID[id] = v; return nil }); err != nil {
		return 0, err
	}

	apiCounts := make([]int64, len(items))
	wrong := 0
	for i, it := range items {
		apiCounts[i] = it.Views
		if dbByID[it.VideoID] != it.Views {
			wrong++
		}
	}
	// Same per-video counts AND the same sorted count list as the DB's top-k
	// means the API returned a correct top-k (ties may order differently).
	match := wrong == 0 && slices.Equal(apiCounts, dbTop)

	label := fmt.Sprintf("%-5s %-8s bucket=%-20s items=%-4d top=%s", window, which, bucket, len(items), topLabel(items))
	switch {
	case match:
		fmt.Printf("  ok   %s\n", label)
	case strict:
		fmt.Printf("  FAIL %s  (%d wrong counts; api=%v db=%v)\n", label, wrong, head(apiCounts), head(dbTop))
		return 1, nil
	default:
		fmt.Printf("  lag  %s  (bucket still moving; cache computed %s ago)\n", label, time.Since(computedAt).Round(time.Second))
	}
	return 0, nil
}

func topLabel(items []topk.Item) string {
	if len(items) == 0 {
		return "-"
	}
	return fmt.Sprintf("%s:%d", items[0].VideoID, items[0].Views)
}

func head(xs []int64) []int64 { return xs[:min(len(xs), 5)] }
