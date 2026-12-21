package shortcode

import (
	"context"
	"sync"
	"testing"
)

func TestEncodeDecode(t *testing.T) {
	cases := map[uint64]string{
		0:             "0",
		61:            "z",
		62:            "10",
		1_000_000_000: "15ftgG", // the article's example: 1B fits in 6 chars
	}
	for n, want := range cases {
		if got := Encode(n); got != want {
			t.Errorf("Encode(%d) = %q, want %q", n, got, want)
		}
		if back, err := Decode(want); err != nil || back != n {
			t.Errorf("Decode(%q) = %d, %v; want %d", want, back, err, n)
		}
	}
	if _, err := Decode("ab-c"); err == nil {
		t.Error("Decode accepted an invalid character")
	}
}

func TestObfuscateIsBijective(t *testing.T) {
	const secret = 0xDEADBEEF
	seen := make(map[string]uint64)
	for n := uint64(0); n < 100_000; n++ {
		code, err := FromCounter(n, secret)
		if err != nil {
			t.Fatal(err)
		}
		if len(code) != CodeLen {
			t.Fatalf("FromCounter(%d) = %q, want %d chars", n, code, CodeLen)
		}
		if prev, dup := seen[code]; dup {
			t.Fatalf("counters %d and %d both map to %q", prev, n, code)
		}
		seen[code] = n
		back, err := ToCounter(code, secret)
		if err != nil || back != n {
			t.Fatalf("ToCounter(%q) = %d, %v; want %d", code, back, err, n)
		}
	}
	if _, err := FromCounter(MaxCounter, secret); err != nil {
		t.Errorf("MaxCounter rejected: %v", err)
	}
	if _, err := FromCounter(MaxCounter+1, secret); err == nil {
		t.Error("counter past MaxCounter accepted")
	}
}

func TestConsecutiveCountersLookDifferent(t *testing.T) {
	a, _ := FromCounter(1000, 42)
	b, _ := FromCounter(1001, 42)
	same := 0
	for i := range a {
		if a[i] == b[i] {
			same++
		}
	}
	if same > 3 {
		t.Errorf("consecutive codes %q and %q share %d positions", a, b, same)
	}
}

func TestHashCode(t *testing.T) {
	a := HashCode("https://example.com|", 0, 7)
	if a != HashCode("https://example.com|", 0, 7) {
		t.Error("HashCode is not deterministic")
	}
	if a == HashCode("https://example.com|", 1, 7) {
		t.Error("salt does not change the code")
	}
	if len(a) != 7 || len(HashCode("x", 0, 2)) != 2 {
		t.Error("wrong length")
	}
	// Small code spaces must collide (birthday bound): 62^2 = 3,844 slots.
	seen := map[string]bool{}
	collisions := 0
	for i := range 500 {
		c := HashCode(string(rune('a'+i%26))+string(rune(i)), 0, 2)
		if seen[c] {
			collisions++
		}
		seen[c] = true
	}
	if collisions == 0 {
		t.Error("expected collisions in a 2-char space")
	}
}

type fakeRedis struct {
	mu    sync.Mutex
	v     int64
	calls int
}

func (f *fakeRedis) IncrBy(_ context.Context, _ string, n int64) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.v += n
	f.calls++
	return f.v, nil
}

func TestCounterBatching(t *testing.T) {
	r := &fakeRedis{}
	// Two "replicas" sharing one Redis.
	c1 := &Counter{Redis: r, Key: "k", Block: 100}
	c2 := &Counter{Redis: r, Key: "k", Block: 100}
	var mu sync.Mutex
	seen := map[uint64]bool{}
	var wg sync.WaitGroup
	for _, c := range []*Counter{c1, c2} {
		for range 10 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 50 {
					v, err := c.Next(context.Background())
					if err != nil {
						t.Error(err)
						return
					}
					mu.Lock()
					if seen[v] {
						t.Errorf("duplicate counter value %d", v)
					}
					seen[v] = true
					mu.Unlock()
				}
			}()
		}
	}
	wg.Wait()
	if len(seen) != 1000 {
		t.Fatalf("got %d values, want 1000", len(seen))
	}
	if r.calls != 10 {
		t.Errorf("made %d INCRBY calls for 1000 codes with block 100, want 10", r.calls)
	}
}
