package agent

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/network"
	"github.com/sahilparekh/reya-browser/internal/network/console"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// ---- network ----

func (a *Agent) network(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.NetworkParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	acc := session.Read
	switch p.Action {
	case "clear", "route", "unroute":
		acc = session.Drive
	}
	return a.run(ctx, c, p.Session, acc, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
		rt := b.Session()
		switch p.Action {
		case "list":
			q := network.Query{ActiveTab: b.Tabs.ActiveTab()}
			if f := p.Filter; f != nil {
				q.URL, q.Method, q.Status, q.Scope, q.Internal = f.URL, f.Method, f.Status, f.Scope, f.Internal
				q.Type = strings.Join(f.Type, ",")
			}
			flt, err := network.ParseQuery(q, time.Now())
			if err != nil {
				return nil, err
			}
			res := rt.Recorder.List(flt)
			return &tools.Result{OK: true, Text: network.RenderList(res, a.maxTokens)}, nil
		case "get":
			if p.ID == "" {
				return nil, tools.MissingParam("id", "get")
			}
			o := network.DetailOptions{Body: "none", MaxTokens: a.maxTokens}
			if p.Body {
				o.Body = "response"
			}
			text, err := rt.Recorder.Detail(ctx, p.ID, o)
			if err != nil {
				return nil, err
			}
			return &tools.Result{OK: true, Text: text}, nil
		case "har":
			flt, err := network.ParseQuery(network.Query{Scope: network.ScopeSession, Tab: "all", Type: "all"}, time.Now())
			if err != nil {
				return nil, err
			}
			res, err := rt.Recorder.ExportHAR(ctx, flt, network.HAROptions{Version: a.svc.Version()})
			if err != nil {
				return nil, err
			}
			return &tools.Result{OK: true, Data: res,
				Artifacts: []tools.Artifact{{Kind: "har", Path: res.Path, Bytes: res.Bytes, MIME: "application/json"}}}, nil
		case "stats":
			return &tools.Result{OK: true, Data: rt.Recorder.Stats()}, nil
		case "clear":
			return &tools.Result{OK: true, Data: map[string]any{"cleared": rt.Recorder.Clear()}}, nil
		case "route":
			if p.Route == nil {
				return nil, tools.MissingParam("route", "route")
			}
			spec := network.RuleSpec{URL: p.Route.Match, Do: p.Route.Action}
			if p.Route.Action == "mock" || p.Route.Action == "modify" {
				// Content the agent writes must not reach a page that holds a secret.
				if err := b.RouteGuard(ctx); err != nil {
					return nil, err
				}
				// Nor, after a cleaning, until the secret it was for is typed.
				if err := rt.RouteCleanGuard(); err != nil {
					return nil, err
				}
			}
			switch p.Route.Action {
			case "mock":
				spec.Mock = &network.Mock{Status: p.Route.Status, Headers: p.Route.Headers, Body: p.Route.Body}
			case "modify":
				spec.Modify = &network.Modify{SetHeaders: p.Route.Headers}
			}
			info, err := rt.Router.AddRule(ctx, spec)
			if err != nil {
				return nil, err
			}
			return &tools.Result{OK: true, Data: info}, nil
		case "unroute":
			id := p.RouteID
			if id == "" {
				return nil, tools.MissingParam("route_id", "unroute")
			}
			if err := rt.Router.RemoveRule(ctx, id); err != nil {
				return nil, err
			}
			return &tools.Result{OK: true, Data: map[string]any{"removed": id}}, nil
		case "routes":
			return &tools.Result{OK: true, Data: map[string]any{"routes": rt.Router.Rules()}}, nil
		}
		return nil, invalid(fmt.Sprintf("unknown action %q", p.Action), "use list, get, har, stats, clear, route, unroute or routes")
	})
}

// ---- console ----

func (a *Agent) console(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.ConsoleParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	return a.run(ctx, c, p.Session, session.Read, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
		rt := b.Session()
		active := b.Tabs.ActiveTab()
		q := console.Query{Level: p.Level, ActiveTab: active, Scope: "nav"}
		if q.Level == "debug" {
			q.Level = "verbose"
		}
		if cur, ok := p.Since.Cursor(); ok && cur > 0 {
			q.Scope, q.After = "session", "n"+strconv.FormatInt(cur, 10)
		}
		if q.Scope == "nav" {
			if t, _, ok := rt.Recorder.NavStart(active); ok {
				q.NavStart = t
			}
		}
		res, err := rt.Console.List(q)
		if err != nil {
			return nil, err
		}
		text := console.Render(res, a.maxTokens)
		if text == "" {
			text = "no console messages"
		}
		return &tools.Result{OK: true, Text: text}, nil
	})
}

// ---- events ----

// maxEventLines bounds an events read.
const maxEventLines = 100

func (a *Agent) events(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.EventsParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	return a.run(ctx, c, p.Session, session.Read, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
		bus := a.svc.Bus()
		f := events.Filter{Session: b.Session().ID(), Types: p.Types}
		since := uint64(max(p.Since, 0))
		pg := bus.Read(f, since, maxEventLines)
		if len(pg.Events) == 0 && p.WaitMS > 0 && pg.Gap == nil {
			wctx, cancel := context.WithTimeout(ctx, time.Duration(p.WaitMS)*time.Millisecond)
			w, err := bus.Wait(wctx, f, pg.Next, maxEventLines)
			cancel()
			if err == nil {
				w.Hidden += pg.Hidden
				pg = w
			} else if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		r := &tools.Result{OK: true, Cursor: pg.Next, Text: a.renderEvents(pg)}
		return r, nil
	})
}

func (a *Agent) renderEvents(pg events.Page) string {
	var b strings.Builder
	if pg.Gap != nil {
		b.WriteString("! some events were dropped before this page; the read restarted from the oldest kept event\n")
	}
	// Events from before the service learned a value it hides are counted, never shown.
	if pg.Hidden > 0 {
		b.WriteString("! " + epoch.Note(pg.Hidden, "event") + "\n")
	}
	if len(pg.Events) == 0 {
		b.WriteString("no new events")
	}
	for _, e := range pg.Events {
		line := fmt.Sprintf("%d %s %s", e.Seq, e.TS.Format("15:04:05.000"), e.Type)
		if e.Tab != "" {
			line += " " + e.Tab
		}
		// Masked again now: a value may have become known after the event was captured.
		if d := strings.TrimSpace(string(a.svc.MaskBytes(e.Data))); d != "" && d != "null" && d != "{}" {
			line += " " + clip(d, 300)
		}
		b.WriteString(line + "\n")
	}
	if pg.More {
		fmt.Fprintf(&b, "more events: read again with since=%d\n", pg.Next)
	}
	return strings.TrimRight(b.String(), "\n")
}
