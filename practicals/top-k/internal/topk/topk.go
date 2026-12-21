// Package topk holds the types and helpers shared by the producer, precompute
// worker, API and verifier: window/bucket math, Redis key names and env config.
package topk

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

// MaxK is the largest K the API serves (from the article's requirements).
const MaxK = 1000

// Windows are the supported tumbling windows. "all" is all-time.
var Windows = []string{"hour", "day", "month", "all"}

// PGTimestamp is the layout used to pass bucket starts to Postgres as
// `timestamp` (without time zone). Everything in this project is UTC.
const PGTimestamp = "2006-01-02 15:04:05"

// Item is one entry of a top-K result.
type Item struct {
	VideoID string `json:"videoId"`
	Views   int64  `json:"views"`
}

// Entry is what the precompute worker caches in Redis for one window bucket.
type Entry struct {
	Window      string    `json:"window"`
	BucketStart string    `json:"bucketStart"` // RFC3339, or "all"
	ComputedAt  time.Time `json:"computedAt"`
	Items       []Item    `json:"items"`
}

// ValidWindow reports whether w is one of Windows.
func ValidWindow(w string) bool {
	for _, x := range Windows {
		if x == w {
			return true
		}
	}
	return false
}

// TableFor returns the Postgres aggregate table backing a window.
func TableFor(window string) string { return "video_views_" + window }

// BucketStart returns the start of the tumbling bucket of `window` that
// contains t. It panics for "all", which has no buckets.
func BucketStart(window string, t time.Time) time.Time {
	t = t.UTC()
	switch window {
	case "hour":
		return t.Truncate(time.Hour)
	case "day":
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	case "month":
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	}
	panic(fmt.Sprintf("topk: window %q has no buckets", window))
}

// PreviousBucketStart returns the start of the last complete bucket before
// the one containing t. This is what "last hour/day/month" means for
// tumbling windows: at 10:06 the last hour is 09:00-10:00.
func PreviousBucketStart(window string, t time.Time) time.Time {
	return BucketStart(window, BucketStart(window, t).Add(-time.Nanosecond))
}

// BucketEnd returns the exclusive end of the bucket starting at start.
func BucketEnd(window string, start time.Time) time.Time {
	switch window {
	case "hour":
		return start.Add(time.Hour)
	case "day":
		return start.AddDate(0, 0, 1)
	case "month":
		return start.AddDate(0, 1, 0)
	}
	panic(fmt.Sprintf("topk: window %q has no buckets", window))
}

// DataKey is the Redis key holding the cached Entry for a bucket,
// e.g. "top-k:hour:2026-12-07T10:00:00Z" (the article's top-k:{window}:{ts}).
func DataKey(window, bucket string) string { return "top-k:" + window + ":" + bucket }

// PointerKey is the Redis key that names the DataKey for the "current"
// (in-progress) or "previous" (last complete) bucket of a window.
func PointerKey(window, which string) string { return "top-k:" + window + ":" + which }

// Env returns the environment variable key, or def if it is unset.
func Env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// EnvInt returns the environment variable key as an int, or def.
func EnvInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

// EnvDuration returns the environment variable key as a duration, or def.
func EnvDuration(key string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(os.Getenv(key)); err == nil {
		return v
	}
	return def
}
