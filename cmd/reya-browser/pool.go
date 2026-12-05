package main

import (
	"cmp"
	"fmt"
	goruntime "runtime"
	"slices"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/display"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// doctorPool describes the warm pool: whether it is on, whether the default sessions can use it,
// and what a running service's pool holds now.
func doctorPool(env doctorEnv, cfg config.Config, dirs config.Dirs) doctorCheck {
	p := cfg.Pool
	c := doctorCheck{Name: "pool", Status: checkOK, Details: map[string]any{
		"size": p.Size, "max_age": p.MaxAge.String(), "min_free_memory_mb": p.MinFreeMemoryMB}}
	if p.Size == 0 {
		c.Summary = "off (pool.size = 0)"
		return c
	}
	c.Summary = fmt.Sprintf("%d browser(s), replaced after %s", p.Size, p.MaxAge)
	// The pool serves only sessions with the default settings, and only headless ones.
	probe := env.display
	if probe == nil {
		probe = probeDisplay
	}
	switch {
	case cfg.Proxy.Default != "":
		c.Status, c.Summary = checkWarn, c.Summary+"; unused: every session gets proxy.default, and proxied sessions start their own browser"
	case !defaultHeadless(cfg, probe):
		c.Status, c.Summary = checkWarn, c.Summary+"; unused: sessions start with a window by default, and only headless ones are pooled (set browser.headless = true)"
	}
	if running, h := env.running(cfg, dirs); running && h != nil {
		if st, ok := session.ReadPoolStatus(dirs.Run); ok && st.PID == h.PID {
			c.Details["now"] = st
			c.Summary += "; now " + poolLine(st)
		}
	}
	return c
}

// defaultHeadless reports whether sessions start headless by default, as the service decides it.
func defaultHeadless(cfg config.Config, probe func(config.Config) displayProbe) bool {
	switch cfg.Browser.Headless {
	case "true":
		return true
	case "false":
		return false
	}
	// auto: headless unless there is a display (a virtual one on Linux with display.mode virtual).
	if goruntime.GOOS == "linux" && cmp.Or(cfg.Display.Mode, display.ModeAuto) == display.ModeVirtual {
		return false
	}
	return !probe(cfg).native.Found()
}

// poolLine is one line about a running pool.
func poolLine(st session.PoolStatus) string {
	s := fmt.Sprintf("%d ready of %d", st.Ready, st.Target)
	if st.Starting > 0 {
		s += fmt.Sprintf(" (+%d starting)", st.Starting)
	}
	if st.Target < st.Size && st.Limited != "" {
		s += fmt.Sprintf(", size %d held down by %s", st.Size, st.Limited)
	}
	var misses []string
	var n uint64
	for r, k := range st.Misses {
		n += k
		misses = append(misses, fmt.Sprintf("%s %d", r, k))
	}
	slices.Sort(misses)
	s += fmt.Sprintf("; %d hit(s), %d miss(es)", st.Hits, n)
	if len(misses) > 0 {
		s += " (" + strings.Join(misses, ", ") + ")"
	}
	if st.LastError != "" && st.Failed > 0 {
		s += fmt.Sprintf("; %d failed start(s), last: %s", st.Failed, st.LastError)
	}
	return s
}
