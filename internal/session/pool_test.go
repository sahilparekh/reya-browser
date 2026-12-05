package session

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/profile"
)

// newPoolHarness is newHarness with a warm pool of size (fast ticks, no refill delay) and no
// downloads root (download folders are decided at launch, which keeps sessions out of the pool).
func newPoolHarness(t *testing.T, size int, mod func(*Options)) *harness {
	t.Helper()
	watchdog(t, 90*time.Second) // a hang fails in seconds, with every goroutine's stack
	h := newHarness(t, func(o *Options) {
		o.DownloadsRoot = ""
		o.Pool = PoolOptions{Size: size, Tick: 20 * time.Millisecond, RefillDelay: time.Millisecond}
		if mod != nil {
			mod(o)
		}
	})
	h.m.StartPool()
	return h
}

// waitPool waits until the pool's status satisfies ok.
func (h *harness) waitPool(t *testing.T, what string, ok func(PoolStatus) bool) PoolStatus {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		st, on := h.m.PoolStatus()
		if !on {
			t.Fatal("the pool is off")
		}
		if ok(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("pool never got %s: %+v", what, st)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// pooled returns the ready entries' ids and pids.
func (h *harness) pooled() (ids []string, pids []int) {
	p := h.m.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range p.ready {
		ids = append(ids, e.id)
		pids = append(pids, e.pre.Browser().PID())
	}
	return ids, pids
}

func alive(pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }

func readyN(n int) func(PoolStatus) bool {
	return func(st PoolStatus) bool { return st.Ready == n && st.Starting == 0 }
}

func TestPoolOffChangesNothing(t *testing.T) {
	h := newHarness(t, nil)
	h.m.StartPool()
	if _, on := h.m.PoolStatus(); on {
		t.Fatal("pool on with size 0")
	}
	c, _ := caller("a")
	s := h.create(t, c, Config{})
	if s.warmed {
		t.Fatal("warmed without a pool")
	}
	if present(filepath.Join(h.o.RunDir, PoolStatusFile)) {
		t.Fatal("status file without a pool")
	}
}

func TestPoolHandsOutItsBrowser(t *testing.T) {
	h := newPoolHarness(t, 1, nil)
	h.waitPool(t, "one ready", readyN(1))
	ids, pids := h.pooled()
	if !present(filepath.Join(h.o.EphemeralRoot, ids[0], profile.UserDataDir)) {
		t.Fatal("the pooled browser's throwaway profile is missing")
	}
	recs, err := proc.ReadRunRecords(filepath.Join(h.o.RunDir, proc.RunRecordSubdir))
	if err != nil || !slices.ContainsFunc(recs, func(r proc.RunRecord) bool { return r.Session == ids[0] && r.PID == pids[0] }) {
		t.Fatalf("no run record for the pooled browser: %+v %v", recs, err)
	}

	c, _ := caller("a")
	s := h.create(t, c, Config{Name: "work"})
	if !s.warmed || s.ID() != ids[0] {
		t.Fatalf("warmed=%v id=%s, want the pooled browser %s", s.warmed, s.ID(), ids[0])
	}
	if pid := s.Supervisor().Info().PID; pid != pids[0] {
		t.Fatalf("pid %d, want the pooled %d", pid, pids[0])
	}
	if d := h.event(t, EventCreated, s.ID()); d["warm"] != true {
		t.Fatalf("created event %v", d)
	}
	if h.leaseOwner(s) != "a" {
		t.Fatal("not leased to its creator")
	}
	if _, err := h.drive(t, c, "work"); err != nil {
		t.Fatal(err)
	}
	st := h.waitPool(t, "a replacement", readyN(1))
	if st.Hits != 1 || st.Launched != 2 {
		t.Fatalf("status %+v", st)
	}
	ids2, _ := h.pooled()
	if ids2[0] == ids[0] {
		t.Fatal("the replacement reuses the handed-out id")
	}

	// Closing the session frees its (formerly pooled) profile as any session's.
	if _, _, err := h.m.Close(ctxT(t), c, "work", false); err != nil {
		t.Fatal(err)
	}
	if present(filepath.Join(h.o.EphemeralRoot, ids[0])) {
		t.Fatal("the session's throwaway profile is still there")
	}
	if alive(pids[0]) {
		t.Fatal("the session's browser still runs")
	}
}

func TestPoolServesOnlyItsOwnLaunch(t *testing.T) {
	h := newPoolHarness(t, 1, nil)
	h.waitPool(t, "one ready", readyN(1))
	ids, _ := h.pooled()
	headed := false
	c, _ := caller("a")
	type miss struct {
		cfg  Config
		miss string
	}
	cases := []miss{
		{Config{Profile: "p1", CreateProfile: true}, PoolMissProfile},
		{Config{Viewport: &Viewport{Width: 1000, Height: 700}}, PoolMissSettings},
		{Config{Locale: "de-DE"}, PoolMissSettings},
		{Config{Timezone: "Asia/Tokyo"}, PoolMissSettings},
		{Config{Proxy: "http://proxy.test:8080"}, PoolMissSettings},
	}
	// A headed launch needs a display, which a Linux machine without one cannot give.
	if runtime.GOOS != "linux" || os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" {
		cases = append(cases, miss{Config{Headless: &headed}, PoolMissSettings})
	}
	for _, tc := range cases {
		s, _, err := h.m.Create(ctxT(t), c, tc.cfg)
		if err != nil {
			t.Fatalf("%+v: %v", tc.cfg, err)
		}
		if s.warmed {
			t.Fatalf("%+v got the pooled browser", tc.cfg)
		}
		if st, _ := h.m.PoolStatus(); st.Misses[tc.miss] == 0 {
			t.Fatalf("%+v: no %s miss: %+v", tc.cfg, tc.miss, st.Misses)
		}
		if _, _, err := h.m.Close(ctxT(t), c, s.ID(), false); err != nil {
			t.Fatal(err)
		}
	}
	h.waitPool(t, "one ready", readyN(1))
	if now, _ := h.pooled(); now[0] != ids[0] {
		t.Fatal("the pooled browser was replaced although nobody took it")
	}

	// A create that fails after taking the browser gives it back untouched.
	h.create(t, c, Config{Name: "dup"})
	h.waitPool(t, "one ready", readyN(1))
	before, _ := h.pooled()
	_, _, err := h.m.Create(ctxT(t), c, Config{Name: "dup"})
	wantCode(t, err, CodeExists)
	if after, _ := h.pooled(); !slices.Equal(before, after) {
		t.Fatalf("pool %v, then %v", before, after)
	}

	// A layer above that rules a create out keeps it from the pool.
	h2 := newPoolHarness(t, 1, func(o *Options) {
		o.Pool.Key = func(cfg Config) (string, string) {
			if cfg.Name == "nope" {
				return "", PoolMissSettings
			}
			return "k", ""
		}
	})
	h2.waitPool(t, "one ready", readyN(1))
	if s := h2.create(t, c, Config{Name: "nope"}); s.warmed {
		t.Fatal("the layer above's miss was ignored")
	}
	if s := h2.create(t, c, Config{Name: "yes"}); !s.warmed {
		t.Fatal("no hand-out")
	}
}

func TestPoolCountsAgainstTheLimit(t *testing.T) {
	h := newPoolHarness(t, 2, func(o *Options) { o.Max = 2 })
	h.waitPool(t, "two ready", readyN(2))
	c, _ := caller("a")
	h.create(t, c, Config{Name: "one"})
	h.waitPool(t, "one ready, limited by the sessions", func(st PoolStatus) bool {
		return readyN(1)(st) && st.Target == 1 && st.Limited == PoolLimitSessions
	})
	_, pids := h.pooled()
	// A session that cannot use the pool still starts at the limit: the pool gives its browser up.
	s := h.create(t, c, Config{Name: "two", Profile: "p", CreateProfile: true})
	if s.warmed {
		t.Fatal("a profile session got the pooled browser")
	}
	h.waitPool(t, "empty", func(st PoolStatus) bool {
		return readyN(0)(st) && st.Target == 0 && st.Discarded[PoolDropShrink] == 1
	})
	deadline := time.Now().Add(10 * time.Second)
	for alive(pids[0]) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if alive(pids[0]) {
		t.Fatal("the given-up browser still runs")
	}
	// A third session meets the limit as before.
	_, _, err := h.m.Create(ctxT(t), c, Config{Name: "three"})
	wantCode(t, err, CodeLimit)
	if _, _, err := h.m.Close(ctxT(t), c, "two", false); err != nil {
		t.Fatal(err)
	}
	h.waitPool(t, "one ready again", readyN(1))
}

func TestPoolReplacesCrashedAndOldBrowsers(t *testing.T) {
	h := newPoolHarness(t, 1, nil)
	h.waitPool(t, "one ready", readyN(1))
	ids, pids := h.pooled()
	if err := syscall.Kill(pids[0], syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	st := h.waitPool(t, "a replacement", func(st PoolStatus) bool { return st.Discarded[PoolDropCrashed] == 1 && st.Ready == 1 })
	now, _ := h.pooled()
	if now[0] == ids[0] {
		t.Fatalf("not replaced: %+v", st)
	}
	deadline := time.Now().Add(10 * time.Second)
	for present(filepath.Join(h.o.EphemeralRoot, ids[0])) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if present(filepath.Join(h.o.EphemeralRoot, ids[0])) {
		t.Fatal("the crashed browser's profile is still there")
	}

	h2 := newPoolHarness(t, 1, func(o *Options) { o.Pool.MaxAge = 300 * time.Millisecond })
	h2.waitPool(t, "one ready", readyN(1))
	h2.waitPool(t, "replacements for age", func(st PoolStatus) bool { return st.Discarded[PoolDropMaxAge] >= 2 })
}

func TestPoolShrinksUnderMemoryPressure(t *testing.T) {
	var free atomic.Uint64
	free.Store(8 << 30)
	h := newPoolHarness(t, 2, func(o *Options) {
		o.Pool.MinFreeMemory = 1 << 30
		o.Pool.FreeMemory = func() (uint64, bool) { return free.Load(), true }
	})
	h.waitPool(t, "two ready", readyN(2))
	free.Store(512 << 20)
	h.waitPool(t, "empty for memory", func(st PoolStatus) bool { return readyN(0)(st) && st.Limited == PoolLimitMemory })
	// Requests still work: they start their own browsers.
	c, _ := caller("a")
	if s := h.create(t, c, Config{}); s.warmed {
		t.Fatal("warmed")
	}
	// Just above the minimum the pool holds still; with room for one more it grows again.
	free.Store(1<<30 + 1)
	time.Sleep(200 * time.Millisecond)
	if st, _ := h.m.PoolStatus(); st.Ready != 0 || st.Launched != 2 {
		t.Fatalf("grew without room: %+v", st)
	}
	free.Store(8 << 30)
	h.waitPool(t, "refilled", readyN(2))
}

func TestPoolColdStartCancelsItsLaunch(t *testing.T) {
	started := make(chan struct{}, 4)
	var cancelled atomic.Int32
	block := atomic.Bool{}
	block.Store(true)
	h := newPoolHarness(t, 1, func(o *Options) {
		o.Pool.Prepare = func(ctx context.Context, w *WarmPrep) (any, func(), error) {
			if !block.Load() {
				return struct{}{}, nil, nil
			}
			started <- struct{}{}
			<-ctx.Done()
			cancelled.Add(1)
			return nil, nil, ctx.Err()
		}
	})
	<-started
	c, _ := caller("a")
	block.Store(false)
	if s := h.create(t, c, Config{Profile: "p", CreateProfile: true}); s.warmed {
		t.Fatal("warmed")
	}
	if cancelled.Load() != 1 {
		t.Fatal("the pool's launch went on during a session's start")
	}
	st := h.waitPool(t, "one ready", readyN(1))
	if st.Failed != 0 {
		t.Fatalf("a cancelled launch counted as failed: %+v", st)
	}
}

func TestPoolMismatchStartsANewBrowser(t *testing.T) {
	var warm atomic.Int32
	h := newPoolHarness(t, 1, func(o *Options) {
		o.Pool.Prepare = func(ctx context.Context, w *WarmPrep) (any, func(), error) {
			w.Launch.EngineArgs = append(w.Launch.EngineArgs, "--lang=fr")
			return "payload", nil, nil
		}
		o.Prepare = func(ctx context.Context, p *Prep) (func(), error) {
			if p.Warm != nil {
				warm.Add(1)
				p.Supervisor.Launch.EngineArgs = append(p.Supervisor.Launch.EngineArgs, "--lang=de") // not the pooled launch
			}
			return nil, nil
		}
	})
	h.waitPool(t, "one ready", readyN(1))
	ids, pids := h.pooled()
	c, _ := caller("a")
	s := h.create(t, c, Config{})
	if s.warmed || warm.Load() != 1 {
		t.Fatalf("warmed=%v warm prepares=%d", s.warmed, warm.Load())
	}
	if s.ID() != ids[0] || s.Supervisor().Info().PID == pids[0] {
		t.Fatal("the session should keep its id and run a new browser")
	}
	if alive(pids[0]) {
		t.Fatal("the pooled browser that did not match still runs")
	}
	if st, _ := h.m.PoolStatus(); st.Misses[PoolMissUnusable] != 1 || st.Hits != 0 {
		t.Fatalf("status %+v", st)
	}
	if _, err := h.drive(t, c, ""); err != nil {
		t.Fatal(err)
	}
}

func TestPoolSweepAndShutdownLeaveNothing(t *testing.T) {
	h := newPoolHarness(t, 2, nil)
	h.waitPool(t, "two ready", readyN(2))
	ids, pids := h.pooled()
	// A sweep (as at start-up) leaves the pool's browsers and profiles alone.
	res, err := h.m.SweepOrphans(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Browsers.Reaped) != 0 || len(res.EphemeralDirs) != 0 {
		t.Fatalf("swept %+v", res)
	}
	for i, id := range ids {
		if !alive(pids[i]) || !present(filepath.Join(h.o.EphemeralRoot, id)) {
			t.Fatalf("pooled %s gone after the sweep", id)
		}
	}
	if !present(filepath.Join(h.o.RunDir, PoolStatusFile)) {
		t.Fatal("no status file")
	}
	if st, ok := ReadPoolStatus(h.o.RunDir); !ok || st.Size != 2 || st.PID != os.Getpid() {
		t.Fatalf("status file %+v", st)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h.m.Shutdown(ctx)
	for _, pid := range pids {
		if alive(pid) {
			t.Fatalf("pooled browser %d still runs", pid)
		}
	}
	if left, _ := os.ReadDir(h.o.EphemeralRoot); len(left) != 0 {
		t.Fatalf("left in the throwaway root: %v", left)
	}
	if recs, _ := proc.ReadRunRecords(filepath.Join(h.o.RunDir, proc.RunRecordSubdir)); len(recs) != 0 {
		t.Fatalf("run records left: %+v", recs)
	}
	if present(filepath.Join(h.o.RunDir, PoolStatusFile)) {
		t.Fatal("status file left")
	}
	c, _ := caller("a")
	_, _, err = h.m.Create(ctxT(t), c, Config{})
	wantCode(t, err, CodeShuttingDown)
}

// A daemon that died with a full pool leaves browsers that the next start's sweep ends.
func TestPoolBrowsersOfADeadDaemonAreSwept(t *testing.T) {
	h := newPoolHarness(t, 1, nil)
	h.waitPool(t, "one ready", readyN(1))
	ids, pids := h.pooled()
	// Pretend the daemon died: its lock on the profile and its run record's daemon are gone.
	p := h.m.pool
	p.mu.Lock()
	e := p.ready[0]
	p.ready = nil
	p.closed = true
	p.mu.Unlock()
	close(p.stop)
	<-p.done
	e.eph.unlock()
	dir := filepath.Join(h.o.RunDir, proc.RunRecordSubdir)
	recs, err := proc.ReadRunRecords(dir)
	if err != nil || len(recs) != 1 {
		t.Fatalf("records %+v %v", recs, err)
	}
	rec := recs[0]
	rec.DaemonPID = 1 << 22 // no such process
	if err := proc.WriteRunRecord(dir, rec); err != nil {
		t.Fatal(err)
	}
	other := newHarness(t, func(o *Options) {
		o.EphemeralRoot, o.RunDir, o.Profiles = h.o.EphemeralRoot, h.o.RunDir, h.o.Profiles
	})
	res, err := other.m.SweepOrphans(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Browsers.Reaped) != 1 || res.Browsers.Reaped[0].PID != pids[0] {
		t.Fatalf("reaped %+v", res.Browsers)
	}
	if alive(pids[0]) || present(filepath.Join(h.o.EphemeralRoot, ids[0])) {
		t.Fatal("the dead daemon's pooled browser or profile is left")
	}
}

// A create that takes a pooled browser and is then refused (here: its name is taken) gives it
// back, and while it holds it the pool does not launch a replacement.
func TestPoolLoanIsNotReplaced(t *testing.T) {
	h := newPoolHarness(t, 1, nil)
	h.waitPool(t, "one ready", readyN(1))
	s := &Session{cfg: h.m.withDefaults(Config{})}
	h.m.takeWarm(ctxT(t), s)
	if s.warm == nil {
		t.Fatal("no pooled browser taken")
	}
	time.Sleep(200 * time.Millisecond) // many pool ticks
	if st, _ := h.m.PoolStatus(); st.Launched != 1 || st.Starting != 0 {
		t.Fatalf("the pool replaced a browser a create still holds: %+v", st)
	}
	h.m.giveBack(s.warm)

	a, _ := caller("a")
	h.create(t, a, Config{Name: "taken", Profile: "p", CreateProfile: true})
	if _, _, err := h.m.Create(ctxT(t), a, Config{Name: "taken"}); err == nil {
		t.Fatal("a second session with the same name was created")
	}
	time.Sleep(200 * time.Millisecond)
	if st, _ := h.m.PoolStatus(); st.Launched != 1 || st.Ready != 1 || st.Hits != 0 {
		t.Fatalf("a refused create cost the pool its browser: %+v", st)
	}
}

// A status file left by a run that crashed is removed at start-up, also when the pool is now off
// (the same pid may come back, as pid 1 in a container).
func TestPoolStaleStatusFileIsRemoved(t *testing.T) {
	h := newHarness(t, nil)
	path := filepath.Join(h.o.RunDir, PoolStatusFile)
	if err := os.MkdirAll(h.o.RunDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"size":2,"pid":`+strconv.Itoa(os.Getpid())+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h.m.StartPool()
	if _, ok := ReadPoolStatus(h.o.RunDir); ok {
		t.Fatal("the stale pool status is still reported")
	}
}
