package metrics

import (
	"bufio"
	"bytes"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// parsed is one family as a Prometheus text parser sees it.
type parsed struct {
	typ     string
	help    bool
	samples []sample
}

type sample struct {
	name   string
	labels map[string]string
	value  float64
}

var (
	sampleRE = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(\{(.*)\})? (\S+)$`)
	pairRE   = regexp.MustCompile(`^([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\["\\n])*)"`)
)

// parseText is a strict reader of the 0.0.4 text format: every line is a HELP, a TYPE or a
// sample; samples follow their family's TYPE; label values are properly escaped; histogram
// buckets are cumulative and end with +Inf equal to _count.
func parseText(t *testing.T, text string) map[string]*parsed {
	t.Helper()
	fams := map[string]*parsed{}
	var cur string
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "# HELP "):
			f := strings.SplitN(line, " ", 4)
			if len(f) < 4 {
				t.Fatalf("bad HELP %q", line)
			}
			if fams[f[2]] != nil {
				t.Fatalf("family %s appears twice", f[2])
			}
			fams[f[2]] = &parsed{help: true}
			cur = f[2]
		case strings.HasPrefix(line, "# TYPE "):
			f := strings.Fields(line)
			if len(f) != 4 || f[2] != cur {
				t.Fatalf("TYPE %q not right after its HELP", line)
			}
			switch f[3] {
			case "counter", "gauge", "histogram":
			default:
				t.Fatalf("type %q", f[3])
			}
			fams[cur].typ = f[3]
		case strings.HasPrefix(line, "#"):
			t.Fatalf("stray comment %q", line)
		default:
			m := sampleRE.FindStringSubmatch(line)
			if m == nil {
				t.Fatalf("bad sample line %q", line)
			}
			name := m[1]
			base := name
			if fams[cur] != nil && fams[cur].typ == "histogram" {
				for _, suf := range []string{"_bucket", "_sum", "_count"} {
					base = strings.TrimSuffix(base, suf)
					if base != name {
						break
					}
				}
			}
			if base != cur {
				t.Fatalf("sample %s outside its family (%s)", name, cur)
			}
			labels := map[string]string{}
			rest := m[3]
			for rest != "" {
				p := pairRE.FindStringSubmatch(rest)
				if p == nil {
					t.Fatalf("bad labels in %q", line)
				}
				if _, dup := labels[p[1]]; dup {
					t.Fatalf("duplicate label in %q", line)
				}
				labels[p[1]] = p[2]
				rest = strings.TrimPrefix(rest[len(p[0]):], ",")
			}
			v, err := strconv.ParseFloat(m[4], 64)
			if err != nil {
				t.Fatalf("bad value in %q", line)
			}
			if fams[cur].typ == "counter" && (v < 0 || math.IsNaN(v)) {
				t.Fatalf("counter below zero: %q", line)
			}
			fams[cur].samples = append(fams[cur].samples, sample{name, labels, v})
		}
	}
	for name, f := range fams {
		if f.typ != "histogram" {
			continue
		}
		last := map[string]float64{}
		count := map[string]float64{}
		inf := map[string]float64{}
		for _, s := range f.samples {
			key := fmt.Sprint(without(s.labels, "le"))
			switch s.name {
			case name + "_bucket":
				if s.value < last[key] {
					t.Fatalf("%s buckets are not cumulative", name)
				}
				last[key] = s.value
				if s.labels["le"] == "+Inf" {
					inf[key] = s.value
				}
			case name + "_count":
				count[key] = s.value
			}
		}
		for k, c := range count {
			if inf[k] != c {
				t.Fatalf("%s %s: +Inf bucket %v != count %v", name, k, inf[k], c)
			}
		}
	}
	return fams
}

func without(m map[string]string, k string) map[string]string {
	out := map[string]string{}
	for a, b := range m {
		if a != k {
			out[a] = b
		}
	}
	return out
}

func render(t *testing.T, r *Registry) string {
	t.Helper()
	var b bytes.Buffer
	if err := r.WriteText(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestTextFormat(t *testing.T) {
	r := NewRegistry()
	c := r.NewCounter("t_calls_total", "Calls.\nSecond line \\ here.", "tool", "outcome")
	c.Inc("open", "ok")
	c.Add(2, "open", "ok")
	c.Inc("click", "error")
	c.Inc(`we"ird\va` + "\nlue")
	plain := r.NewCounter("t_plain_total", "Never touched.")
	_ = plain
	g := r.NewGauge("t_level", "A gauge.")
	g.Set(-1.5)
	h := r.NewHistogram("t_seconds", "Durations.", []float64{0.1, 1, 0.1}, "tool")
	h.Observe(0.05, "open")
	h.Observe(0.5, "open")
	h.Observe(3, "open")
	r.NewGaugeFunc("t_func", "Produced at write time.", []string{"state"}, func(emit func(float64, ...string)) {
		emit(2, "ready")
		emit(1, "ready") // same labels: summed
		emit(math.Inf(1), "inf")
	})
	text := render(t, r)
	fams := parseText(t, text)
	for _, name := range []string{"t_calls_total", "t_plain_total", "t_level", "t_seconds", "t_func"} {
		if fams[name] == nil {
			t.Errorf("family %s missing in\n%s", name, text)
		}
	}
	for _, want := range []string{
		`t_calls_total{tool="open",outcome="ok"} 3`,
		`t_calls_total{tool="click",outcome="error"} 1`,
		`t_calls_total{tool="we\"ird\\va\nlue",outcome=""} 1`,
		"t_plain_total 0",
		"t_level -1.5",
		`t_seconds_bucket{tool="open",le="0.1"} 1`,
		`t_seconds_bucket{tool="open",le="1"} 2`,
		`t_seconds_bucket{tool="open",le="+Inf"} 3`,
		`t_seconds_sum{tool="open"} 3.55`,
		`t_seconds_count{tool="open"} 3`,
		`t_func{state="ready"} 3`,
		`t_func{state="inf"} +Inf`,
		"# HELP t_calls_total Calls.\\nSecond line \\\\ here.",
		"# TYPE t_seconds histogram",
	} {
		if !strings.Contains(text, want+"\n") {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	// Output is stable: same state, same bytes.
	if again := render(t, r); again != text {
		t.Errorf("output not stable:\n%s\nvs\n%s", text, again)
	}
}

func TestSeriesBounded(t *testing.T) {
	r := NewRegistry()
	c := r.NewCounter("t_bounded_total", "Bounded.", "code")
	for i := range 1000 {
		c.Inc(fmt.Sprintf("CODE_%d", i))
	}
	fams := parseText(t, render(t, r))
	s := fams["t_bounded_total"].samples
	if len(s) != DefaultMaxSeries {
		t.Errorf("%d series, want %d", len(s), DefaultMaxSeries)
	}
	if got := c.Value(Other); got != 1000-(DefaultMaxSeries-1) {
		t.Errorf("other = %v", got)
	}
	// Long values are cut.
	c2 := r.NewCounter("t_long_total", "Long.", "v")
	c2.Inc(strings.Repeat("é", 100))
	for _, smp := range parseText(t, render(t, r))["t_long_total"].samples {
		if len(smp.labels["v"]) > 64 {
			t.Errorf("label value of %d bytes", len(smp.labels["v"]))
		}
	}
}

func TestRegistrationRules(t *testing.T) {
	for _, bad := range []func(r *Registry){
		func(r *Registry) { r.NewCounter("bad-name", "x") },
		func(r *Registry) { r.NewCounter("ok_total", "x", "le") },
		func(r *Registry) { r.NewCounter("ok_total", "x", "__x") },
		func(r *Registry) { r.NewCounter("dup", "x"); r.NewGauge("dup", "y") },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Error("registration accepted")
				}
			}()
			bad(NewRegistry())
		}()
	}
}

func TestConcurrentUse(t *testing.T) {
	r := NewRegistry()
	c := r.NewCounter("t_c_total", "c", "k")
	h := r.NewHistogram("t_h", "h", []float64{1}, "k")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 500 {
				c.Inc(strconv.Itoa(j % 5))
				h.Observe(float64(i), "x")
				if j%100 == 0 {
					_ = r.WriteText(&bytes.Buffer{})
				}
			}
		}()
	}
	wg.Wait()
	total := 0.0
	for k := range 5 {
		total += c.Value(strconv.Itoa(k))
	}
	if total != 4000 {
		t.Errorf("total %v", total)
	}
	parseText(t, render(t, r))
}
