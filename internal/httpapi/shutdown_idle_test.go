package httpapi

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// A shutdown asked with ?if_idle=1 goes ahead only when the engine says it is idle.
func TestShutdownIfIdle(t *testing.T) {
	var stopped atomic.Int32
	var idle atomic.Bool
	f := newFixture(t, func(o *Options) {
		o.OnShutdown = func() { stopped.Add(1) }
		o.StopIfIdle = func() bool { return idle.Load() }
	})
	r := f.do(req{method: http.MethodPost, path: "/v1/admin/shutdown?if_idle=1", token: opTok})
	if r.status != http.StatusConflict || r.code() != string(CodeBusy) {
		t.Fatalf("busy: %d %s", r.status, r.code())
	}
	time.Sleep(50 * time.Millisecond)
	if stopped.Load() != 0 {
		t.Fatal("stopped although sessions are open")
	}
	idle.Store(true)
	if r := f.do(req{method: http.MethodPost, path: "/v1/admin/shutdown?if_idle=1", token: opTok}); r.status != http.StatusOK {
		t.Fatalf("idle: %d %s", r.status, r.code())
	}
	deadline := time.Now().Add(5 * time.Second)
	for stopped.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if stopped.Load() != 1 {
		t.Fatal("not stopped when idle")
	}
	// Without the hook the conditional form is refused rather than treated as a plain stop.
	g := newFixture(t, func(o *Options) { o.OnShutdown = func() { stopped.Add(1) } })
	if r := g.do(req{method: http.MethodPost, path: "/v1/admin/shutdown?if_idle=1", token: opTok}); r.status != http.StatusNotImplemented {
		t.Fatalf("no hook: %d", r.status)
	}
}
