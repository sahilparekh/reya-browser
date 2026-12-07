package session

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/launcher"
)

// Every engine in its own process (the daemon, each `mcp` process, a one-shot `tool` call,
// `login`, `replay`) starts a warm pool, and all of them keep its status in the same file of
// the shared run directory. One that stops removes the file, and a pool that keeps running
// writes it again only when its counters change: `status` and `doctor` lose the daemon's pool.
func TestReviewPoolStatusFileRemovedByAnotherPool(t *testing.T) {
	daemon := newPoolHarness(t, 1, nil)
	daemon.waitPool(t, "one ready", readyN(1))
	// The file is written just after the pool's state changes: give the writer a moment.
	if !waitPoolFile(daemon.o.RunDir, 5*time.Second) {
		_, err := os.ReadFile(filepath.Join(daemon.o.RunDir, PoolStatusFile))
		t.Fatalf("no status file for the running pool: %v", err)
	}
	// Another engine on the same directories (an `mcp` process, a `tool` call) comes and goes.
	other := newPoolHarness(t, 1, func(o *Options) { o.RunDir = daemon.o.RunDir })
	other.waitPool(t, "one ready", readyN(1))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	other.m.Shutdown(ctx)

	time.Sleep(300 * time.Millisecond) // many pool ticks of the first engine
	if _, ok := ReadPoolStatus(daemon.o.RunDir); !ok {
		st, _ := daemon.m.PoolStatus()
		t.Fatalf("the running pool's status file is gone after another engine stopped (pool %+v)", st)
	}
}

// The memory check holds growth back only by a fixed 256 MiB of slack, and once free memory is
// below the minimum it gives up every pooled browser at once. When one idle browser costs more
// than the slack, the pool launches a browser, drops it on the next tick, launches again after
// the launch gap, and so on for as long as the machine sits near the minimum.
func TestReviewPoolMemoryCheckChurns(t *testing.T) {
	const (
		minFree    = 1 << 30
		perBrowser = 300 << 20 // a little more than the slack
	)
	var pp atomic.Pointer[pool]
	free := func() (uint64, bool) {
		p := pp.Load()
		if p == nil {
			return 8 << 30, true
		}
		p.mu.Lock()
		n := len(p.ready) + p.starting
		p.mu.Unlock()
		return minFree + poolMemorySlack + 10<<20 - uint64(n)*perBrowser, true
	}
	h := newHarness(t, func(o *Options) {
		o.DownloadsRoot = ""
		o.Pool = PoolOptions{Size: 2, Tick: 20 * time.Millisecond, RefillDelay: time.Millisecond,
			MinFreeMemory: minFree, FreeMemory: free}
	})
	pp.Store(h.m.pool)
	h.m.StartPool()
	time.Sleep(3 * time.Second)
	st, _ := h.m.PoolStatus()
	if st.Launched > 2 {
		t.Fatalf("the pool keeps starting and dropping browsers near the memory minimum: %d launched, %d dropped for memory in 3s (%+v)",
			st.Launched, st.Discarded[PoolDropShrink], st)
	}
}

// After a launch the pool waits poolLaunchGap (500ms) before the next, and after a hand-out
// RefillDelay; but nothing wakes the loop when that time is up, so the next launch waits for
// the next tick (5s by default). Filling a pool of 4 takes about 15s, not about 2s.
func TestReviewPoolRefillWaitsForTheTick(t *testing.T) {
	start := time.Now()
	h := newPoolHarness(t, 2, func(o *Options) { o.Pool.Tick = 4 * time.Second })
	h.waitPool(t, "two ready", readyN(2))
	if d := time.Since(start); d > 2500*time.Millisecond {
		t.Fatalf("two browsers took %s although the launch gap is %s: the second launch waited for the tick", d.Round(time.Millisecond), poolLaunchGap)
	}
}

// sameLaunch is the last check that a pooled browser is the one the session would have started,
// but it lists the fields it compares by hand: a launch setting it does not list (now Host,
// which decides the sandbox and shared-memory switches, and the connection's call timeout and
// mailbox bounds) is never compared, and nothing fails when launcher.Options gains a field.
func TestReviewSameLaunchIsNotExhaustive(t *testing.T) {
	// What Adopt replaces or what does not change the browser.
	ignored := map[string]bool{
		"Logger": true, "InUse": true,
		"CDP.Policy": true, "CDP.Audit": true, "CDP.OnNotice": true, "CDP.Logger": true,
	}
	var unchecked []string
	var walk func(prefix string, typ reflect.Type, get func(*launcher.Options) reflect.Value)
	walk = func(prefix string, typ reflect.Type, get func(*launcher.Options) reflect.Value) {
		for i := range typ.NumField() {
			f := typ.Field(i)
			if !f.IsExported() {
				continue
			}
			name := prefix + f.Name
			if ignored[name] {
				continue
			}
			field := func(o *launcher.Options) reflect.Value { return get(o).Field(i) }
			if name == "CDP" {
				walk("CDP.", f.Type, field)
				continue
			}
			var a, b launcher.Options
			if !mutate(field(&b)) {
				t.Fatalf("cannot vary %s (%s)", name, f.Type)
			}
			if sameLaunch(a, b) {
				unchecked = append(unchecked, name)
			}
		}
	}
	walk("", reflect.TypeFor[launcher.Options](), func(o *launcher.Options) reflect.Value { return reflect.ValueOf(o).Elem() })
	if len(unchecked) > 0 {
		t.Fatalf("launches that differ in %v count as the same launch", unchecked)
	}
}

// mutate gives v a value other than its zero value.
func mutate(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1)
	case reflect.Slice:
		e := reflect.New(v.Type().Elem()).Elem()
		mutate(e)
		v.Set(reflect.Append(v, e))
	case reflect.Pointer:
		p := reflect.New(v.Type().Elem())
		mutate(p.Elem())
		v.Set(p)
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() && mutate(v.Field(i)) {
				return true
			}
		}
		return false
	case reflect.Func:
		// A hook (the connection's transport): any function is another launch than none.
		typ := v.Type()
		v.Set(reflect.MakeFunc(typ, func([]reflect.Value) []reflect.Value {
			out := make([]reflect.Value, typ.NumOut())
			for i := range out {
				out[i] = reflect.Zero(typ.Out(i))
			}
			return out
		}))
	default:
		return false
	}
	return true
}

// waitPoolFile waits up to d for a readable pool status file in runDir.
func waitPoolFile(runDir string, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if _, ok := ReadPoolStatus(runDir); ok {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}
