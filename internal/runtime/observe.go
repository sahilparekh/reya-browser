package runtime

import (
	"context"
	"errors"
	"sync"

	"github.com/sahilparekh/reya-browser/internal/tabs"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// observeTypes are the targets whose traffic and log are captured.
var observeTypes = []string{"page", "iframe", "worker", "service_worker", "shared_worker"}

// observeHook attaches network capture, request interception and console capture to every
// target before it runs. The three attaches are independent and start together, so their first
// calls reach the browser in one burst: on a tab opened without access to its opener the browser
// runs the tab as soon as the hook has sent its calls, and only that first burst is sure to land
// before the page's first request.
func observeHook(rt *Session, m *targets.Manager, tr *tabs.Tracker) targets.Hook {
	return targets.Hook{
		Name:     "observe",
		Priority: targets.PriorityNetwork,
		Types:    observeTypes,
		Run: func(ctx context.Context, t *targets.Target) error {
			s := t.Session()
			tab := tabOf(m, tr, t.Info(), 0)
			typ := t.Type()
			var wg sync.WaitGroup
			errs := make([]error, 3)
			run := func(i int, fn func() error) {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs[i] = fn()
				}()
			}
			run(0, func() error { return rt.Recorder.Attach(ctx, s, tab) })
			if typ == "page" || typ == "iframe" {
				run(1, func() error { return rt.Router.Attach(ctx, s, tab) })
			}
			run(2, func() error { return rt.Console.Attach(ctx, s, tab) })
			wg.Wait()
			return errors.Join(errs...)
		},
	}
}

// tabOf returns the tab a target's traffic belongs to: a page's own tab, the tab of the page an
// iframe or dedicated worker belongs to, or "sw" for service and shared workers.
func tabOf(m *targets.Manager, tr *tabs.Tracker, info targets.Info, depth int) string {
	switch info.Type {
	case "page":
		return tr.TabOf(info.TargetID)
	case "service_worker", "shared_worker":
		return "sw"
	}
	if depth > 16 || info.ParentSession == "" {
		return ""
	}
	parent := m.BySession(info.ParentSession)
	if parent == nil {
		return ""
	}
	return tabOf(m, tr, parent.Info(), depth+1)
}
