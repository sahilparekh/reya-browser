package session

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// chromeHarness is a manager on real, headless Chrome with temp directories. It skips
// without Chrome or in -short mode.
func chromeHarness(t *testing.T) *harness {
	t.Helper()
	base := chrometest.Options(t, nil)
	return newHarness(t, func(o *Options) {
		o.Resolve = func(_ context.Context, engine string) (browser.Binary, error) {
			return browser.Binary{Engine: engine, Path: base.Path}, nil
		}
		o.Launch = launcher.Options{
			ExtraArgs: base.ExtraArgs, AllowUnsafeArgs: base.AllowUnsafeArgs, StartTimeout: base.StartTimeout,
		}
	})
}

func gone(pid int) bool {
	p, err := proc.Info(pid)
	return proc.IsNotFound(err) || (err == nil && p.Zombie)
}

func pageCount(t *testing.T, inst *supervisor.Instance) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := inst.Targets.WaitFor(ctx, func(i targets.Info) bool { return i.Type == "page" }); err != nil {
		t.Fatalf("no page target: %v", err)
	}
	n := 0
	for _, p := range inst.Targets.Pages() {
		if p.Subtype == "" {
			n++
		}
	}
	return n
}

func TestChromeSessionsOnProfiles(t *testing.T) {
	t.Parallel()
	h := chromeHarness(t)
	a, _ := caller("mcp:a")
	b, _ := caller("mcp:b")

	e := h.create(t, a, Config{Name: "e"})
	w := h.create(t, a, Config{Name: "w", Profile: "work", CreateProfile: true})
	ei, wi := e.Supervisor().Info(), w.Supervisor().Info()
	if ei.PID == wi.PID || ei.UserDataDir == wi.UserDataDir || ei.PID <= 0 || wi.PID <= 0 {
		t.Fatalf("sessions share a browser: %+v / %+v", ei, wi)
	}
	_, _, err := h.m.Create(ctxT(t), b, Config{Profile: "work"})
	wantCode(t, err, profile.CodeInUse)

	// Closing one session ends its whole browser and deletes its throwaway profile; the other
	// stays ready.
	start := time.Now()
	if _, _, err := h.m.Close(ctxT(t), a, "e", false); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	e.mu.Lock()
	rep := e.closeRep
	e.mu.Unlock()
	if rep != nil {
		t.Logf("close took %s (ended by %q, exit %s)", took, rep.EndedBy, rep.Exit.String())
	} else {
		t.Logf("close took %s", took)
	}
	// Only a hang fails: a loaded runner can take seconds to stop Chrome.
	if took > 30*time.Second {
		t.Errorf("close took %s", took)
	}
	if !gone(ei.PID) || present(filepath.Join(h.o.EphemeralRoot, e.ID())) {
		t.Fatal("the closed session left its browser or profile behind")
	}
	if _, err := w.Do(ctxT(t), a, Read, nil); err != nil || w.State() != StateReady {
		t.Fatalf("the other session: %v, %s", err, w.State())
	}

	// Open more tabs, then kill the browser: the session crashes and frees the profile.
	_, err = w.Do(ctxT(t), a, Drive, func(ctx context.Context, inst *supervisor.Instance) error {
		for range 2 {
			if _, err := inst.Targets.Open(ctx, "about:blank", targets.OpenOptions{Background: true}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := killPID(wi.PID); err != nil {
		t.Fatal(err)
	}
	h.event(t, EventCrashed, w.ID())
	_, err = h.drive(t, a, "w")
	wantCode(t, err, CodeCrashed)
	if by := h.store.InUseBy("work"); by != "" {
		t.Fatalf("profile still held by %q", by)
	}
	if _, _, err := h.m.Close(ctxT(t), a, "w", false); err != nil {
		t.Fatal(err)
	}

	// The relaunch is not held up by the killed browser's lock and restores no tabs.
	start = time.Now()
	w2 := h.create(t, a, Config{Name: "w", Profile: "work"})
	t.Logf("relaunch after a kill took %s", time.Since(start))
	_, err = w2.Do(ctxT(t), a, Read, func(_ context.Context, inst *supervisor.Instance) error {
		if n := pageCount(t, inst); n != 1 {
			t.Errorf("%d page targets after the relaunch, want 1", n)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m, err := h.store.Meta("work")
	if err != nil || profile.Major(m.EngineVersion) == 0 || m.LastSession != w2.ID() {
		t.Fatalf("meta = %+v, %v", m, err)
	}
}
