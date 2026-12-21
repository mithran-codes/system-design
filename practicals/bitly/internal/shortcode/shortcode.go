// Package shortcode turns numbers and hashes into base62 short codes.
//
// Two strategies from the Hello Interview Bitly breakdown:
//
//   - Counter ("great"): a global Redis counter hands out unique integers.
//     Each one is scrambled (bijectively, so uniqueness is preserved) and
//     base62-encoded to exactly CodeLen characters. No collisions by construction.
//   - Hash ("good"): SHA-256 of the input plus a salt, truncated to n base62
//     characters. The same input gives the same code, but truncation means two
//     inputs can collide, so the caller must check and retry with salt+1.
package shortcode

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
)

const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// CodeLen is the fixed length of counter-generated codes. 62^7 ≈ 3.5 trillion.
const CodeLen = 7

// idBits bounds counter values so a scrambled id always fits in CodeLen
// characters: 2^41 ≈ 2.2 trillion < 62^7.
const (
	idBits = 41
	idMask = uint64(1)<<idBits - 1
	// mult is odd, so multiplying by it mod 2^41 is a bijection.
	mult = uint64(0x1F3B5A7C9D1)
)

// MaxCounter is the largest counter value FromCounter accepts.
const MaxCounter = idMask

var multInv = func() uint64 {
	// Newton's iteration for the inverse of an odd number mod 2^64:
	// each step doubles the number of correct low bits (3 → 6 → … → 96).
	inv := mult
	for range 5 {
		inv *= 2 - mult*inv
	}
	return inv & idMask
}()

// Encode returns n in base62 with no padding ("0" for 0).
func Encode(n uint64) string {
	if n == 0 {
		return "0"
	}
	var buf [11]byte // 62^11 > 2^64
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = alphabet[n%62]
		n /= 62
	}
	return string(buf[i:])
}

// Decode parses a base62 string produced by Encode.
func Decode(s string) (uint64, error) {
	if s == "" {
		return 0, errors.New("empty code")
	}
	var n uint64
	for _, c := range []byte(s) {
		d := strings.IndexByte(alphabet, c)
		if d < 0 {
			return 0, fmt.Errorf("invalid base62 character %q", c)
		}
		if n > (^uint64(0)-uint64(d))/62 {
			return 0, errors.New("base62 value overflows uint64")
		}
		n = n*62 + uint64(d)
	}
	return n, nil
}

func pad(s string, n int) string {
	if len(s) >= n {
		return s
	}
	return strings.Repeat("0", n-len(s)) + s
}

// Obfuscate maps a counter value to a scrambled id in [0, 2^41).
// It multiplies by an odd constant mod 2^41 (spreads bits, so consecutive
// counters don't give look-alike codes), then XORs with the secret (the
// article's "XOR with a secret key" defence against enumeration).
// Both steps are invertible, so distinct inputs give distinct outputs.
func Obfuscate(n, secret uint64) uint64 {
	return ((n * mult) & idMask) ^ (secret & idMask)
}

// Deobfuscate inverts Obfuscate.
func Deobfuscate(x, secret uint64) uint64 {
	return ((x ^ (secret & idMask)) * multInv) & idMask
}

// FromCounter turns a counter value into a CodeLen-character code.
func FromCounter(n, secret uint64) (string, error) {
	if n > MaxCounter {
		return "", fmt.Errorf("counter %d exceeds the %d-bit code space", n, idBits)
	}
	return pad(Encode(Obfuscate(n, secret)), CodeLen), nil
}

// ToCounter recovers the counter value from a counter-generated code.
func ToCounter(code string, secret uint64) (uint64, error) {
	x, err := Decode(code)
	if err != nil {
		return 0, err
	}
	if x > idMask {
		return 0, errors.New("code is outside the counter code space")
	}
	return Deobfuscate(x, secret), nil
}

// HashCode returns n base62 characters taken from SHA-256(input + ":" + salt).
// It uses the low-order digits of the first 8 hash bytes, which are close to
// uniform. (Padding and taking the leading digits would skew the first
// character, because 2^64 is well below 62^11.)
func HashCode(input string, salt, n int) string {
	if n < 1 || n > 10 {
		panic("HashCode: n must be between 1 and 10")
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", input, salt)))
	v := binary.BigEndian.Uint64(sum[:8])
	out := make([]byte, n)
	for i := n - 1; i >= 0; i-- {
		out[i] = alphabet[v%62]
		v /= 62
	}
	return string(out)
}

// Incrementer is the one Redis call the counter needs (INCRBY).
type Incrementer interface {
	IncrBy(ctx context.Context, key string, n int64) (int64, error)
}

// Counter implements counter batching: one INCRBY reserves a block of Block
// values for this process, which then hands them out from memory. Unused
// values in a block are lost on restart. That leaves gaps, which is fine,
// because uniqueness is all that matters.
type Counter struct {
	Redis Incrementer
	Key   string
	Block int64

	mu           sync.Mutex
	next, end    int64
	Reservations int64 // number of INCRBY calls made (for /stats)
}

// Next returns the next unique counter value.
func (c *Counter) Next(ctx context.Context) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.next >= c.end {
		hi, err := c.Redis.IncrBy(ctx, c.Key, c.Block)
		if err != nil {
			return 0, fmt.Errorf("reserve counter block: %w", err)
		}
		c.next, c.end = hi-c.Block, hi
		c.Reservations++
	}
	v := c.next
	c.next++
	return uint64(v), nil
}
