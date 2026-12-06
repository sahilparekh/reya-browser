package vault

import (
	"crypto/rand"
	"encoding/binary"
	"math/bits"
	"slices"
)

// acMatcher is a multi-pattern matcher (Aho–Corasick) that reports occurrences of
// all patterns in one left-to-right pass, following failure links and never going
// back to rescan text, so crafted values cannot make masking quadratic.
//
// States of depth < denseDepth carry a full 256-entry transition row, so ordinary
// text, which rarely gets deeper than a couple of bytes into any pattern, costs about
// one table lookup per byte. Deeper states keep sorted sparse children.
//
// Only the first trieCap bytes of a pattern go into the trie. A longer pattern is
// confirmed, when its trie prefix is found, by comparing a polynomial hash of the
// candidate text with the pattern's hash (modulo 2^61-1, with a random base chosen
// per matcher). A hash collision can only cause over-masking, never a miss, and its
// chance is below len/2^61 per candidate. This keeps the build cost of a very long
// value bounded (a few thousand states instead of one per byte of every form) and the
// confirmation O(1) per candidate.
//
// The matcher holds secret-derived bytes in its transitions; it is unexported and has
// no printing methods.
type acMatcher struct {
	depth    []int32
	fail     []int32
	out      []int32 // the pattern of at most trieCap bytes ending exactly at this state, or -1
	long     []int32 // the first longer pattern whose trie prefix ends here, or -1 (more via longNext)
	match    []int32 // this state if it is terminal, else the nearest terminal state on the failure chain, or -1
	dict     []int32 // the nearest terminal state on the failure chain (excluding self), or -1
	rep      []int32 // some pattern whose prefix this state is
	denseRow []int32 // index into dense, or -1
	// dense holds rows of 256 transitions. An entry e >= 0 is the dense row of a
	// target state that has no match (the common case, followed without any other
	// lookup); e < 0 is ^target for every other target.
	dense    []int32
	rowState []int32 // dense row -> state
	fastRow  []int32 // denseRow[s] when s is dense and matches nothing, else -1
	childLo  []int32 // sparse children of state s: keys[childLo[s]:childLo[s+1]]
	keys     []byte
	next     []int32

	patLen   []int32
	longNext []int32  // next longer pattern sharing the same trie prefix, or -1
	longHash []uint64 // hash of a longer pattern
	longPow  []uint64 // base^len of a longer pattern
	base     uint64
	maxLen   int
}

const (
	denseDepth = 3
	// trieCap is the longest pattern prefix kept in the trie.
	trieCap = 256
	hashMod = 1<<61 - 1
)

func mulMod(a, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	// 2^61 ≡ 1 and 2^64 ≡ 8 (mod 2^61-1); a, b < 2^61 so hi < 2^58.
	r := (lo & hashMod) + (lo >> 61) + (hi << 3)
	r = (r & hashMod) + (r >> 61)
	if r >= hashMod {
		r -= hashMod
	}
	return r
}

func addMod(a, b uint64) uint64 {
	r := a + b
	if r >= hashMod {
		r -= hashMod
	}
	return r
}

func hashBytes(base uint64, b []byte) uint64 {
	var h uint64
	for _, c := range b {
		h = addMod(mulMod(h, base), uint64(c)+1)
	}
	return h
}

func powMod(base uint64, n int) uint64 {
	r := uint64(1)
	for ; n > 0; n >>= 1 {
		if n&1 == 1 {
			r = mulMod(r, base)
		}
		base = mulMod(base, base)
	}
	return r
}

// textHash lazily computes prefix hashes of a text.
type textHash struct {
	text []byte
	base uint64
	h    []uint64 // h[i] = hash(text[:i])
}

// equal reports whether hash(text[start:end]) == want, given pow = base^(end-start).
func (t *textHash) equal(start, end int, want, pow uint64) bool {
	if t.h == nil {
		t.h = make([]uint64, 1, len(t.text)+1)
	}
	for len(t.h) <= end {
		i := len(t.h) - 1
		t.h = append(t.h, addMod(mulMod(t.h[i], t.base), uint64(t.text[i])+1))
	}
	got := addMod(t.h[end], hashMod-mulMod(t.h[start], pow))
	return got == want
}

// newACMatcher builds a matcher over patterns. Empty patterns are ignored; for
// duplicate patterns the first one wins.
func newACMatcher(patterns [][]byte) *acMatcher {
	m := &acMatcher{
		patLen:   make([]int32, len(patterns)),
		longNext: make([]int32, len(patterns)),
		longHash: make([]uint64, len(patterns)),
		longPow:  make([]uint64, len(patterns)),
	}
	var seed [8]byte
	rand.Read(seed[:])
	m.base = 256 + binary.LittleEndian.Uint64(seed[:])%(hashMod-512)

	// The trie, as first-child / next-sibling lists while it is being built.
	firstChild := []int32{-1}
	sibling := []int32{-1}
	label := []byte{0}
	m.depth = []int32{0}
	m.out = []int32{-1}
	m.long = []int32{-1}
	m.rep = []int32{-1}
	for pi, p := range patterns {
		m.patLen[pi] = int32(len(p))
		m.longNext[pi] = -1
		if len(p) == 0 {
			continue
		}
		m.maxLen = max(m.maxLen, len(p))
		s := int32(0)
		for _, c := range p[:min(len(p), trieCap)] {
			if m.rep[s] < 0 {
				m.rep[s] = int32(pi)
			}
			ch := firstChild[s]
			for ch >= 0 && label[ch] != c {
				ch = sibling[ch]
			}
			if ch < 0 {
				ch = int32(len(firstChild))
				firstChild = append(firstChild, -1)
				sibling = append(sibling, firstChild[s])
				label = append(label, c)
				m.depth = append(m.depth, m.depth[s]+1)
				m.out = append(m.out, -1)
				m.long = append(m.long, -1)
				m.rep = append(m.rep, -1)
				firstChild[s] = ch
			}
			s = ch
		}
		if m.rep[s] < 0 {
			m.rep[s] = int32(pi)
		}
		switch {
		case len(p) > trieCap:
			m.longHash[pi] = hashBytes(m.base, p)
			m.longPow[pi] = powMod(m.base, len(p))
			m.longNext[pi] = m.long[s]
			m.long[s] = int32(pi)
		case m.out[s] < 0:
			m.out[s] = int32(pi)
		}
	}

	n := len(firstChild)
	m.fail = make([]int32, n)
	m.match = make([]int32, n)
	m.dict = make([]int32, n)
	m.denseRow = make([]int32, n)
	m.childLo = make([]int32, n+1)
	m.keys = make([]byte, 0, n-1)
	m.next = make([]int32, 0, n-1)
	// Sparse children, sorted by byte, in state order.
	var kids []int32
	for i := 0; i < n; i++ {
		m.denseRow[i] = -1
		m.childLo[i] = int32(len(m.keys))
		kids = kids[:0]
		for ch := firstChild[i]; ch >= 0; ch = sibling[ch] {
			kids = append(kids, ch)
		}
		slices.SortFunc(kids, func(a, b int32) int { return int(label[a]) - int(label[b]) })
		for _, ch := range kids {
			m.keys = append(m.keys, label[ch])
			m.next = append(m.next, ch)
		}
	}
	m.childLo[n] = int32(len(m.keys))

	terminal := func(s int32) bool { return m.out[s] >= 0 || m.long[s] >= 0 }
	// Breadth-first: failure links, dictionary links and dense rows. A state's
	// failure target is strictly shallower, so its row and links are ready.
	queue := make([]int32, 0, n)
	queue = append(queue, 0)
	for qi := 0; qi < len(queue); qi++ {
		s := queue[qi]
		m.dict[s] = -1
		if s != 0 {
			if f := m.fail[s]; terminal(f) {
				m.dict[s] = f
			} else {
				m.dict[s] = m.dict[f]
			}
		}
		m.match[s] = m.dict[s]
		if terminal(s) {
			m.match[s] = s
		}
		if m.depth[s] < denseDepth {
			row := int32(len(m.dense) / 256)
			m.denseRow[s] = row
			m.rowState = append(m.rowState, s)
			m.dense = append(m.dense, make([]int32, 256)...)
			base := int(row) * 256
			for c := 0; c < 256; c++ {
				if s == 0 {
					m.dense[base+c] = ^int32(0) // root
				} else {
					m.dense[base+c] = m.dense[int(m.denseRow[m.fail[s]])*256+c]
				}
			}
			for j := m.childLo[s]; j < m.childLo[s+1]; j++ {
				m.dense[base+int(m.keys[j])] = ^m.next[j]
			}
		}
		for j := m.childLo[s]; j < m.childLo[s+1]; j++ {
			child := m.next[j]
			if s != 0 {
				m.fail[child] = m.step(m.fail[s], m.keys[j])
			}
			queue = append(queue, child)
		}
	}
	// Re-encode targets that are dense and match nothing as their row, now that
	// every state's row and match are known.
	m.fastRow = make([]int32, n)
	for st := range m.fastRow {
		m.fastRow[st] = -1
		if m.denseRow[st] >= 0 && m.match[st] < 0 {
			m.fastRow[st] = m.denseRow[st]
		}
	}
	for i, e := range m.dense {
		if t := ^e; m.fastRow[t] >= 0 {
			m.dense[i] = m.fastRow[t]
		}
	}
	return m
}

func (m *acMatcher) decode(e int32) int32 {
	if e >= 0 {
		return m.rowState[e]
	}
	return ^e
}

// step is the full transition function: goto, else follow failure links.
func (m *acMatcher) step(s int32, c byte) int32 {
	for {
		if r := m.denseRow[s]; r >= 0 {
			return m.decode(m.dense[int(r)<<8|int(c)])
		}
		lo, hi := m.childLo[s], m.childLo[s+1]
		for j := lo; j < hi; j++ {
			if m.keys[j] == c {
				return m.next[j]
			}
			if m.keys[j] > c {
				break
			}
		}
		if s == 0 {
			return 0
		}
		s = m.fail[s]
	}
}

// Results of an acceptFunc.
const (
	acceptYes   = iota // the occurrence counts
	acceptNo           // it does not
	acceptLater        // it depends on text that has not arrived yet
)

// acceptFunc decides whether an occurrence of a pattern (of at most trieCap bytes)
// at text[start:end] counts. It is how standalone-only patterns are filtered.
type acceptFunc func(pat int32, start, end int) int

// matchCand is one accepted occurrence.
type matchCand struct {
	start, end int
	pat        int32
}

// scanResult is what one scan found.
type scanResult struct {
	cands []matchCand
	// frontier: every occurrence that starts before it is in cands (len(text) when
	// final). Occurrences at or after it are left for a later scan with more text.
	frontier int
	state    int32
	// tailStart/tailPat: the earliest partial occurrence that runs off the end of
	// the text (tailPat -1 when there is none). Nothing is masked on it: hiding the
	// start of a value would tell whoever wrote the text that a value starts so.
	tailStart int
	tailPat   int32
}

// scan reports occurrences in text[from:]; text[:from] is look-behind context only.
// At each end offset it keeps only the earliest-starting accepted occurrence: the
// others ending there lie inside it. With final false, text may continue later.
func (m *acMatcher) scan(text []byte, from int, final bool, accept acceptFunc) scanResult {
	n := len(text)
	res := scanResult{tailPat: -1, tailStart: n}
	undecided := n
	th := textHash{text: text, base: m.base}
	s := int32(0)
	i := from
	for i < n {
		if row := m.fastRow[s]; row >= 0 {
			// Fast path: follow no-match dense states with one load per byte.
			e := row
			for i < n {
				e = m.dense[int(row)<<8|int(text[i])]
				i++
				if e < 0 {
					break
				}
				row = e
			}
			if e >= 0 {
				s = m.rowState[row]
				break
			}
			s = ^e
		} else {
			c := text[i]
			i++
			if r := m.denseRow[s]; r >= 0 {
				s = m.decode(m.dense[int(r)<<8|int(c)])
			} else {
				s = m.step(s, c)
			}
		}
		if q := m.match[s]; q >= 0 {
			undecided = m.collect(&res, &th, text, q, i, final, accept, undecided)
		}
	}
	res.state = s
	if d := int(m.depth[s]); d > 0 && n-d < res.tailStart {
		res.tailStart, res.tailPat = n-d, m.rep[s]
	}
	res.frontier = n
	if !final {
		res.frontier = min(n-int(m.depth[s]), undecided)
	}
	return res
}

// collect walks the terminal states on the failure chain from q, for occurrences
// ending at end, deepest (earliest start) first, and records the first accepted one.
func (m *acMatcher) collect(res *scanResult, th *textHash, text []byte, q int32, end int, final bool, accept acceptFunc, undecided int) int {
	for ; q >= 0; q = m.dict[q] {
		start := end - int(m.depth[q])
		if p := m.long[q]; p >= 0 {
			best, bestPat := -1, int32(-1)
			for ; p >= 0; p = m.longNext[p] {
				e := start + int(m.patLen[p])
				if e > len(text) {
					if !final {
						undecided = min(undecided, start)
					}
					if start < res.tailStart {
						res.tailStart, res.tailPat = start, p
					}
					continue
				}
				if e > best && th.equal(start, e, m.longHash[p], m.longPow[p]) {
					best, bestPat = e, p
				}
			}
			if bestPat >= 0 {
				res.cands = append(res.cands, matchCand{start: start, end: best, pat: bestPat})
				return undecided
			}
		}
		if p := m.out[q]; p >= 0 {
			switch accept(p, start, end) {
			case acceptYes:
				res.cands = append(res.cands, matchCand{start: start, end: end, pat: p})
				return undecided
			case acceptLater:
				return min(undecided, start)
			}
		}
	}
	return undecided
}
