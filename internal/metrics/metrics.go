// Package metrics is a small registry of counters, gauges and histograms written out in the
// Prometheus text exposition format (version 0.0.4), without a client library.
//
// Label values are bounded: each labelled family keeps at most a fixed number of series, and
// values past that limit are folded into one series whose labels all read "other". Callers must
// still only use labels whose values come from a small known set (tool names, error codes,
// outcomes), never URLs, session names or anything a page or an agent chose.
package metrics

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// ContentType is the media type of WriteText's output.
const ContentType = "text/plain; version=0.0.4; charset=utf-8"

// DefaultMaxSeries bounds the series of one labelled family.
const DefaultMaxSeries = 200

// Other is the label value of the series that collects values past a family's limit.
const Other = "other"

var (
	nameRE  = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	labelRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

// Registry holds metric families in registration order. It is safe for concurrent use.
type Registry struct {
	mu       sync.Mutex
	families []*family
	names    map[string]bool
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{names: map[string]bool{}} }

type kind string

const (
	kindCounter   kind = "counter"
	kindGauge     kind = "gauge"
	kindHistogram kind = "histogram"
)

type family struct {
	name, help string
	kind       kind
	labels     []string
	max        int

	mu     sync.Mutex
	series map[string]*series // by joined label values

	buckets []float64 // histograms

	// collect, when set, produces the samples at write time instead of series.
	collect func(emit func(v float64, labelValues ...string))
}

type series struct {
	values []string
	v      float64
	// histograms
	counts []uint64
	sum    float64
	count  uint64
}

func (r *Registry) add(f *family) *family {
	if !nameRE.MatchString(f.name) {
		panic("metrics: invalid metric name " + strconv.Quote(f.name))
	}
	for _, l := range f.labels {
		if !labelRE.MatchString(l) || strings.HasPrefix(l, "__") || l == "le" {
			panic("metrics: invalid label name " + strconv.Quote(l))
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.names[f.name] {
		panic("metrics: duplicate metric " + f.name)
	}
	r.names[f.name] = true
	if f.max <= 0 {
		f.max = DefaultMaxSeries
	}
	f.series = map[string]*series{}
	r.families = append(r.families, f)
	return f
}

// Counter is a family of monotonically increasing values.
type Counter struct{ f *family }

// Gauge is a family of values that go up and down.
type Gauge struct{ f *family }

// Histogram is a family of observations counted into buckets.
type Histogram struct{ f *family }

// NewCounter registers a counter family.
func (r *Registry) NewCounter(name, help string, labels ...string) *Counter {
	return &Counter{r.add(&family{name: name, help: help, kind: kindCounter, labels: labels})}
}

// NewGauge registers a gauge family.
func (r *Registry) NewGauge(name, help string, labels ...string) *Gauge {
	return &Gauge{r.add(&family{name: name, help: help, kind: kindGauge, labels: labels})}
}

// NewHistogram registers a histogram family with the given upper bounds (sorted; +Inf is added).
func (r *Registry) NewHistogram(name, help string, buckets []float64, labels ...string) *Histogram {
	b := slices.Clone(buckets)
	sort.Float64s(b)
	b = slices.Compact(b)
	if n := len(b); n > 0 && math.IsInf(b[n-1], 1) {
		b = b[:n-1]
	}
	return &Histogram{r.add(&family{name: name, help: help, kind: kindHistogram, labels: labels, buckets: b})}
}

// NewCounterFunc registers a counter whose samples are produced when written. emit must be
// called with as many label values as labels.
func (r *Registry) NewCounterFunc(name, help string, labels []string, collect func(emit func(v float64, labelValues ...string))) {
	r.add(&family{name: name, help: help, kind: kindCounter, labels: labels, collect: collect})
}

// NewGaugeFunc registers a gauge whose samples are produced when written.
func (r *Registry) NewGaugeFunc(name, help string, labels []string, collect func(emit func(v float64, labelValues ...string))) {
	r.add(&family{name: name, help: help, kind: kindGauge, labels: labels, collect: collect})
}

// Add adds v (which must not be negative) to the series of the label values.
func (c *Counter) Add(v float64, labelValues ...string) {
	if v < 0 || math.IsNaN(v) {
		return
	}
	c.f.update(labelValues, func(s *series) { s.v += v })
}

// Inc adds one.
func (c *Counter) Inc(labelValues ...string) { c.Add(1, labelValues...) }

// Value returns a series' value (tests and summaries).
func (c *Counter) Value(labelValues ...string) float64 { return c.f.value(labelValues) }

// Set sets the series of the label values.
func (g *Gauge) Set(v float64, labelValues ...string) {
	g.f.update(labelValues, func(s *series) { s.v = v })
}

// Add adds v to the series of the label values.
func (g *Gauge) Add(v float64, labelValues ...string) {
	g.f.update(labelValues, func(s *series) { s.v += v })
}

// Observe counts v into the series of the label values.
func (h *Histogram) Observe(v float64, labelValues ...string) {
	if math.IsNaN(v) {
		return
	}
	h.f.update(labelValues, func(s *series) {
		if s.counts == nil {
			s.counts = make([]uint64, len(h.f.buckets))
		}
		for i, b := range h.f.buckets {
			if v <= b {
				s.counts[i]++
			}
		}
		s.sum += v
		s.count++
	})
}

// normalize fits label values to the family: as many as labels, valid UTF-8, bounded length.
func (f *family) normalize(vals []string) []string {
	out := make([]string, len(f.labels))
	for i := range out {
		if i < len(vals) {
			out[i] = cleanValue(vals[i])
		}
	}
	return out
}

func cleanValue(v string) string {
	v = strings.ToValidUTF8(v, "�")
	if len(v) > 64 {
		cut := 64
		for cut > 0 && !utf8.RuneStart(v[cut]) {
			cut--
		}
		v = v[:cut]
	}
	return v
}

func (f *family) update(vals []string, fn func(*series)) {
	vals = f.normalize(vals)
	key := strings.Join(vals, "\xff")
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.series[key]
	if s == nil {
		if len(f.series) >= f.max-1 && len(f.labels) > 0 {
			// The last slot is kept for the overflow series.
			vals = make([]string, len(f.labels))
			for i := range vals {
				vals[i] = Other
			}
			key = strings.Join(vals, "\xff")
			s = f.series[key]
		}
		if s == nil {
			s = &series{values: vals}
			f.series[key] = s
		}
	}
	fn(s)
}

func (f *family) value(vals []string) float64 {
	vals = f.normalize(vals)
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.series[strings.Join(vals, "\xff")]; s != nil {
		return s.v
	}
	return 0
}

// WriteText writes every family in the text exposition format: families in registration order,
// series sorted by their label values.
func (r *Registry) WriteText(w io.Writer) error {
	r.mu.Lock()
	fams := slices.Clone(r.families)
	r.mu.Unlock()
	bw := bufio.NewWriter(w)
	for _, f := range fams {
		f.write(bw)
	}
	return bw.Flush()
}

func (f *family) snapshot() []*series {
	if f.collect != nil {
		var out []*series
		seen := map[string]*series{}
		f.collect(func(v float64, vals ...string) {
			vals = f.normalize(vals)
			key := strings.Join(vals, "\xff")
			if s := seen[key]; s != nil {
				s.v += v // the same labels twice: summed, so the output stays valid
				return
			}
			if len(seen) >= f.max {
				return
			}
			s := &series{values: vals, v: v}
			seen[key] = s
			out = append(out, s)
		})
		return out
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*series, 0, len(f.series))
	for _, s := range f.series {
		c := *s
		c.values = slices.Clone(s.values)
		c.counts = slices.Clone(s.counts)
		out = append(out, &c)
	}
	return out
}

func (f *family) write(w *bufio.Writer) {
	ss := f.snapshot()
	sort.Slice(ss, func(i, j int) bool { return slices.Compare(ss[i].values, ss[j].values) < 0 })
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", f.name, escapeHelp(f.help), f.name, f.kind)
	if len(f.labels) == 0 && len(ss) == 0 && f.collect == nil {
		// An unlabelled family always shows its value, zero before the first change.
		ss = []*series{{}}
	}
	for _, s := range ss {
		if f.kind != kindHistogram {
			fmt.Fprintf(w, "%s%s %s\n", f.name, labelPairs(f.labels, s.values, "", ""), formatFloat(s.v))
			continue
		}
		counts := s.counts
		if counts == nil {
			counts = make([]uint64, len(f.buckets))
		}
		for i, b := range f.buckets {
			fmt.Fprintf(w, "%s_bucket%s %d\n", f.name, labelPairs(f.labels, s.values, "le", formatFloat(b)), counts[i])
		}
		fmt.Fprintf(w, "%s_bucket%s %d\n", f.name, labelPairs(f.labels, s.values, "le", "+Inf"), s.count)
		fmt.Fprintf(w, "%s_sum%s %s\n", f.name, labelPairs(f.labels, s.values, "", ""), formatFloat(s.sum))
		fmt.Fprintf(w, "%s_count%s %d\n", f.name, labelPairs(f.labels, s.values, "", ""), s.count)
	}
}

func labelPairs(names, vals []string, extraName, extraVal string) string {
	if len(names) == 0 && extraName == "" {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, n := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		v := ""
		if i < len(vals) {
			v = vals[i]
		}
		b.WriteString(n)
		b.WriteString(`="`)
		b.WriteString(escapeValue(v))
		b.WriteByte('"')
	}
	if extraName != "" {
		if len(names) > 0 {
			b.WriteByte(',')
		}
		b.WriteString(extraName)
		b.WriteString(`="`)
		b.WriteString(extraVal)
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

var (
	valueEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)
	helpEscaper  = strings.NewReplacer(`\`, `\\`, "\n", `\n`)
)

func escapeValue(s string) string { return valueEscaper.Replace(s) }
func escapeHelp(s string) string  { return helpEscaper.Replace(s) }

func formatFloat(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}
