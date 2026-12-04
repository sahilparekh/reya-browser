package stealth

import (
	"crypto/rand"
	"encoding/binary"
)

// maxSeed keeps seeds exactly representable as JSON numbers in any reader
// (2^53), so persona.json round-trips through JavaScript tools unchanged.
const maxSeed = 1<<53 - 1

// rng is a small deterministic generator (SplitMix64). Its output is defined
// here, not by the standard library, so a seed derives the same persona on
// every Go version.
type rng struct{ s uint64 }

func newRNG(seed uint64, stream string) *rng {
	r := &rng{s: seed}
	for _, c := range []byte(stream) {
		r.s ^= uint64(c)
		r.next()
	}
	return r
}

func (r *rng) next() uint64 {
	r.s += 0x9e3779b97f4a7c15
	z := r.s
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// intn returns a value in [0, n). n must be positive.
func (r *rng) intn(n int) int {
	return int(r.next() % uint64(n))
}

// between returns a value in [lo, hi].
func (r *rng) between(lo, hi int) int {
	if hi <= lo {
		return lo
	}
	return lo + r.intn(hi-lo+1)
}

// float returns a value in [0, 1).
func (r *rng) float() float64 {
	return float64(r.next()>>11) / (1 << 53)
}

// weighted returns an index into weights, chosen in proportion to them.
func (r *rng) weighted(weights []int) int {
	total := 0
	for _, w := range weights {
		total += w
	}
	x := r.intn(total)
	for i, w := range weights {
		if x < w {
			return i
		}
		x -= w
	}
	return len(weights) - 1
}

// randomSeed returns a fresh seed in [1, maxSeed].
func randomSeed() uint64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("stealth: crypto/rand failed: " + err.Error())
	}
	return binary.LittleEndian.Uint64(b[:])%maxSeed + 1
}
