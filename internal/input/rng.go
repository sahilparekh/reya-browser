package input

import "math"

// RNG is the deterministic random source of humanized input: the same seed
// gives the same numbers on every platform and Go version, so a test (or a
// replay) that fixes the seed gets exactly the same event stream. It is
// xoshiro256** seeded through splitmix64; it is not for cryptography.
//
// An RNG is not safe for concurrent use.
type RNG struct {
	s [4]uint64
}

// NewRNG returns a source seeded with seed.
func NewRNG(seed uint64) *RNG {
	r := &RNG{}
	x := seed
	for i := range r.s {
		x, r.s[i] = splitmix64(x)
	}
	return r
}

func splitmix64(x uint64) (next, out uint64) {
	x += 0x9e3779b97f4a7c15
	z := x
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return x, z ^ (z >> 31)
}

// MixSeed derives an independent seed from seed and a label, so one session
// seed can give each tab (or each purpose) its own stream.
func MixSeed(seed uint64, label string) uint64 {
	// FNV-1a over the label, then through splitmix so nearby inputs land
	// far apart.
	h := uint64(14695981039346656037)
	for i := 0; i < len(label); i++ {
		h ^= uint64(label[i])
		h *= 1099511628211
	}
	_, out := splitmix64(seed ^ h)
	return out
}

func rotl(x uint64, k uint) uint64 { return (x << k) | (x >> (64 - k)) }

// Uint64 returns the next 64 random bits.
func (r *RNG) Uint64() uint64 {
	s := &r.s
	out := rotl(s[1]*5, 7) * 9
	t := s[1] << 17
	s[2] ^= s[0]
	s[3] ^= s[1]
	s[1] ^= s[2]
	s[0] ^= s[3]
	s[2] ^= t
	s[3] = rotl(s[3], 45)
	return out
}

// Float64 returns a number in [0, 1).
func (r *RNG) Float64() float64 { return float64(r.Uint64()>>11) / (1 << 53) }

// Intn returns a number in [0, n); 0 when n <= 0.
func (r *RNG) Intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.Uint64() % uint64(n))
}

// Uniform returns a number in [a, b).
func (r *RNG) Uniform(a, b float64) float64 { return a + (b-a)*r.Float64() }

// Tri returns a number in [a, b] with a triangular distribution peaking in
// the middle: human timings cluster around a typical value and rarely touch
// the ends of their range.
func (r *RNG) Tri(a, b float64) float64 { return a + (b-a)*(r.Float64()+r.Float64())/2 }

// Bool returns true with probability p.
func (r *RNG) Bool(p float64) bool {
	if p <= 0 {
		return false
	}
	return r.Float64() < p
}

// Normal returns a standard normal number (Box-Muller; one draw of two
// uniforms per call keeps the stream simple to reason about).
func (r *RNG) Normal() float64 {
	u1 := r.Float64()
	for u1 == 0 {
		u1 = r.Float64()
	}
	u2 := r.Float64()
	return math.Sqrt(-2*math.Log(u1)) * math.Cos(2*math.Pi*u2)
}

// Sign returns -1 or 1 with equal probability.
func (r *RNG) Sign() float64 {
	if r.Uint64()&1 == 0 {
		return -1
	}
	return 1
}
