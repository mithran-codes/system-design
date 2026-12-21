package topk

import (
	"testing"
	"time"
)

func TestBuckets(t *testing.T) {
	now := time.Date(2026, 3, 1, 0, 6, 30, 0, time.UTC) // 00:06 on the 1st of a month
	cases := []struct {
		window        string
		current, prev string
		prevEnd       string
	}{
		{"hour", "2026-03-01T00:00:00Z", "2026-02-28T23:00:00Z", "2026-03-01T00:00:00Z"},
		{"day", "2026-03-01T00:00:00Z", "2026-02-28T00:00:00Z", "2026-03-01T00:00:00Z"},
		{"month", "2026-03-01T00:00:00Z", "2026-02-01T00:00:00Z", "2026-03-01T00:00:00Z"},
	}
	for _, c := range cases {
		cur := BucketStart(c.window, now).Format(time.RFC3339)
		prev := PreviousBucketStart(c.window, now)
		if cur != c.current {
			t.Errorf("%s current = %s, want %s", c.window, cur, c.current)
		}
		if got := prev.Format(time.RFC3339); got != c.prev {
			t.Errorf("%s previous = %s, want %s", c.window, got, c.prev)
		}
		if got := BucketEnd(c.window, prev).Format(time.RFC3339); got != c.prevEnd {
			t.Errorf("%s previous end = %s, want %s", c.window, got, c.prevEnd)
		}
	}
}

func TestBucketStartConvertsToUTC(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	got := BucketStart("day", time.Date(2026, 12, 8, 2, 0, 0, 0, ist)) // = Dec 7 20:30 UTC
	if want := "2026-12-07T00:00:00Z"; got.Format(time.RFC3339) != want {
		t.Errorf("got %s, want %s", got.Format(time.RFC3339), want)
	}
}
