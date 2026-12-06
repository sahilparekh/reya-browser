package detect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// Waits. They are generous: a slow two-core CI runner starting workers,
// frames and a service worker in a fresh profile can take several seconds.
const (
	pageTimeout  = 90 * time.Second
	pollInterval = 100 * time.Millisecond
)

// probeOptions selects the steps of one probe run.
type probeOptions struct {
	// input drives the pointer and keyboard and checks the events.
	input bool
	// popups opens a popup and a new tab from the page.
	popups bool
	// act runs on the probe tab after the page reported and before the
	// final read (the regression guards break something here).
	act func(ctx context.Context, s *cdp.Session) error
	// windows is how many tabs and same-site popups the window-geometry
	// phase opens; 0 skips it.
	windows int
}

// observation is everything one probe run saw.
type observation struct {
	result pageResult
	live   liveView
	events []event
	extra  extraView
	// popups maps "open" (window.open with an opener) and "link"
	// (target=_blank, no opener) to what that tab reported itself.
	popups    map[string]*popupResult
	inputRan  bool
	inputErr  string
	popupsRan bool
	popupErr  string
	world     string
	initFails []initFailure
	windows   *windowPhase
}

// Run opens the probe page in a new tab, drives input and popups the way a
// session's actions do, reads every result through an isolated world, and
// returns the report, including the protocol audit of the run. It leaves
// the browser running; a later Run opens a fresh tab.
func (h *Harness) Run(ctx context.Context) (*Report, error) {
	return h.run(ctx, probeOptions{input: true, popups: true, windows: h.windowOpens()})
}

func (h *Harness) run(ctx context.Context, o probeOptions) (*Report, error) {
	start := markOf(h.audit)
	obs, err := h.observe(ctx, o)
	if err != nil {
		return nil, err
	}
	var rec []Check
	if h.dom != nil && o.input {
		if rec, err = h.recordingChecks(ctx); err != nil {
			return nil, err
		}
	}
	end := markOf(h.audit)
	rep := h.evaluate(obs)
	rep.Checks = append(rep.Checks, rec...)
	rep.Audit = summarizeAudit(h.audit, start, end)
	rep.Checks = append(rep.Checks, auditChecks(rep.Audit)...)
	rep.finish()
	return rep, nil
}

// windowOpens is the window-geometry phase's size from the options.
func (h *Harness) windowOpens() int {
	switch n := h.opts.WindowOpens; {
	case n < 0:
		return 0
	case n == 0:
		return DefaultWindowOpens
	default:
		return n
	}
}

// newReport fills the run's description.
func (h *Harness) newReport() *Report {
	mode := "headed"
	if h.opts.Headless {
		mode = "headless"
	}
	p := h.id.Persona()
	scr := p.Screen
	if h.opts.Headless {
		scr = h.id.HeadlessScreen()
	}
	return &Report{
		Mode: mode, Browser: h.b.Version().Product, OS: runtime.GOOS,
		Persona: PersonaSummary{Locale: p.Locale, Timezone: p.Timezone,
			Screen: fmt.Sprintf("%dx%d@%g", scr.Width, scr.Height, scr.DPR),
			Window: fmt.Sprintf("%dx%d", p.Window.Width, p.Window.Height)},
	}
}

// probeURL is the probe page with the other site for its cross-site frame.
func probeURL() string {
	return "https://" + ProbeHost + "/probe/index.html?other=" + "https://" + OtherHost
}

func (h *Harness) observe(ctx context.Context, o probeOptions) (*observation, error) {
	obs := &observation{popups: map[string]*popupResult{}, world: h.reg.Name()}
	failsBefore := len(h.initFailures())
	tg, err := h.m.Open(ctx, probeURL(), targets.OpenOptions{})
	if err != nil {
		return nil, fmt.Errorf("detect: opening the probe page: %w", err)
	}
	s := tg.Session()
	defer h.closeTab(tg.ID())

	if err := h.readJSON(ctx, s, "result", func(raw string) bool {
		if json.Unmarshal([]byte(raw), &obs.result) != nil {
			return false
		}
		return obs.result.Done
	}); err != nil {
		return nil, fmt.Errorf("detect: the probe page did not finish: %w", err)
	}
	if o.input {
		obs.inputRan = true
		if err := h.driveInput(ctx, s); err != nil {
			obs.inputErr = err.Error()
		}
	}
	if o.popups {
		obs.popupsRan = true
		if err := h.drivePopups(ctx, s, obs); err != nil {
			obs.popupErr = err.Error()
		}
	}
	if o.act != nil {
		if err := o.act(ctx, s); err != nil {
			return nil, fmt.Errorf("detect: %w", err)
		}
	}
	// Two more rounds of the page's own checks after the last step.
	var first liveView
	if err := h.readJSON(ctx, s, "live", func(raw string) bool { return json.Unmarshal([]byte(raw), &first) == nil }); err != nil {
		return nil, err
	}
	if err := h.readJSON(ctx, s, "live", func(raw string) bool {
		return json.Unmarshal([]byte(raw), &obs.live) == nil && obs.live.Seq >= first.Seq+2
	}); err != nil {
		return nil, err
	}
	if err := h.readJSON(ctx, s, "events", func(raw string) bool {
		return json.Unmarshal([]byte(raw), &obs.events) == nil && len(obs.events) >= obs.live.Events
	}); err != nil {
		return nil, err
	}
	if raw, err := h.text(ctx, s, "extra"); err == nil && raw != "" {
		_ = json.Unmarshal([]byte(raw), &obs.extra)
	}
	if o.windows > 0 {
		obs.windows = h.observeWindows(ctx, o.windows)
	}
	obs.initFails = h.initFailures()[failsBefore:]
	return obs, nil
}

// jsText reads an element's text from our isolated world.
const jsText = `function (id) { var e = document.getElementById(id); return e ? e.textContent : ''; }`

func (h *Harness) text(ctx context.Context, s *cdp.Session, id string) (string, error) {
	var out string
	err := h.reg.CallValue(ctx, s, "", jsText, []any{id}, &out)
	return out, err
}

// readJSON polls the element id until accept takes its text.
func (h *Harness) readJSON(ctx context.Context, s *cdp.Session, id string, accept func(string) bool) error {
	ctx, cancel := context.WithTimeout(ctx, pageTimeout)
	defer cancel()
	var last string
	var lastErr error
	for {
		raw, err := h.text(ctx, s, id)
		if err == nil && raw != "" && accept(raw) {
			return nil
		}
		last, lastErr = raw, err
		select {
		case <-ctx.Done():
			if len(last) > 300 {
				last = last[:300] + "…"
			}
			return fmt.Errorf("#%s not ready (last read %q, %v): %w", id, last, lastErr, ctx.Err())
		case <-time.After(pollInterval):
		}
	}
}

func (h *Harness) closeTab(id target.ID) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = cdproto.Call(ctx, h.b.Conn().Browser(), target.CloseTarget, target.CloseTargetParams{TargetID: id})
}

func (h *Harness) front(ctx context.Context, s *cdp.Session) error {
	_, err := cdproto.Call(ctx, s, page.BringToFront, cdproto.Empty{})
	return err
}

// jsRect returns an element's box in viewport coordinates, read from our
// isolated world (the page's hooked functions never see it).
const jsRect = `function (id) {
  var e = document.getElementById(id); if (!e) return null;
  var r = e.getBoundingClientRect(); return [r.left, r.top, r.width, r.height];
}`

func (h *Harness) target(ctx context.Context, s *cdp.Session, id string) (input.Target, error) {
	var r []float64
	if err := h.reg.CallValue(ctx, s, "", jsRect, []any{id}, &r); err != nil {
		return input.Target{}, err
	}
	if len(r) != 4 || r[2] <= 0 || r[3] <= 0 {
		return input.Target{}, fmt.Errorf("#%s has no box", id)
	}
	q := input.Quad{r[0], r[1], r[0] + r[2], r[1], r[0] + r[2], r[1] + r[3], r[0], r[1] + r[3]}
	return input.Target{Quad: q, Point: q.Center()}, nil
}

// typed is the text the keyboard check types.
const typed = "Probe Text 42"

// driveInput clicks the target button and types into the field with the
// session's humanized driver.
func (h *Harness) driveInput(ctx context.Context, s *cdp.Session) error {
	if err := h.front(ctx, s); err != nil {
		return err
	}
	for _, id := range []string{"target", "field"} {
		t, err := h.target(ctx, s, id)
		if err != nil {
			return err
		}
		if err := h.human.Click(ctx, s, t, input.ClickOpts{Button: input.Left, Count: 1}); err != nil {
			return fmt.Errorf("clicking #%s: %w", id, err)
		}
	}
	if err := h.human.TypeText(ctx, s, typed); err != nil {
		return fmt.Errorf("typing: %w", err)
	}
	return nil
}

// drivePopups clicks the popup button (window.open, the page reads the new
// window at once) and the target=_blank link, and reads what each new tab
// reported about itself.
func (h *Harness) drivePopups(ctx context.Context, s *cdp.Session, obs *observation) error {
	var errs []error
	for _, step := range []struct{ via, id string }{{"open", "popup-btn"}, {"link", "blank-link"}} {
		if err := h.front(ctx, s); err != nil {
			return err
		}
		t, err := h.target(ctx, s, step.id)
		if err != nil {
			return err
		}
		if err := h.human.Click(ctx, s, t, input.ClickOpts{Button: input.Left, Count: 1}); err != nil {
			return fmt.Errorf("clicking #%s: %w", step.id, err)
		}
		pr, err := h.readPopup(ctx, step.via)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", step.via, err))
			continue
		}
		obs.popups[step.via] = pr
	}
	if obs.popups["open"] != nil {
		// The page hears from its popup too; wait for that message.
		_ = h.readJSON(ctx, s, "extra", func(raw string) bool {
			return json.Unmarshal([]byte(raw), &obs.extra) == nil && len(obs.extra.Popups) > 0 && obs.extra.OpenerView != nil
		})
	}
	return errors.Join(errs...)
}

func (h *Harness) readPopup(ctx context.Context, via string) (*popupResult, error) {
	wctx, cancel := context.WithTimeout(ctx, pageTimeout)
	defer cancel()
	info, err := h.m.WaitFor(wctx, func(i targets.Info) bool {
		return i.Type == "page" && i.Attached && strings.Contains(i.URL, "/probe/popup.html?via="+via)
	})
	if err != nil {
		return nil, fmt.Errorf("the new tab did not appear: %w", err)
	}
	defer h.closeTab(info.TargetID)
	tg := h.m.Target(info.TargetID)
	if tg == nil {
		return nil, errors.New("the new tab closed")
	}
	select {
	case <-tg.Ready():
	case <-wctx.Done():
		return nil, wctx.Err()
	}
	var pr popupResult
	if err := h.readJSON(ctx, tg.Session(), "result", func(raw string) bool {
		return json.Unmarshal([]byte(raw), &pr) == nil
	}); err != nil {
		return nil, err
	}
	return &pr, nil
}
