package runtime

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/network"
	"github.com/sahilparekh/reya-browser/internal/stealth/pace"
	"github.com/sahilparekh/reya-browser/internal/tabs"
)

// EventWall is published on the session's bus when a page turns out to be a wall (a bot check, a
// CAPTCHA, a sign-in wall, a block or a rate limit).
const EventWall = "stealth.wall"

// pacing keeps one session polite to the sites it visits: one pacer per level, keyed inside by
// registrable domain, and the last main-frame document answer of each tab for recognising walls.
// It outlives browser restarts like the rest of the session.
type pacing struct {
	base pace.Level
	cfg  func(pace.Level) pace.Config

	mu     sync.Mutex
	pacers map[pace.Level]*pace.Pacer
	seq    uint64
	docs   map[string]Document
}

// Document is a tab's latest main-frame document answer as the network recorder saw it.
type Document struct {
	// Seq increases with every document answer of the session.
	Seq    uint64
	URL    string
	Status int
	// Header holds the response headers, values already redacted.
	Header http.Header
}

// levelRank orders the pace levels from fastest to slowest.
func levelRank(l pace.Level) int {
	switch l {
	case pace.LevelStandard:
		return 1
	case pace.LevelStrict:
		return 2
	}
	return 0
}

func newPacing(base pace.Level, cfg func(pace.Level) pace.Config) *pacing {
	if cfg == nil {
		cfg = pace.Defaults
	}
	if base == "" {
		base = pace.LevelStandard
	}
	return &pacing{base: base, cfg: cfg, pacers: map[pace.Level]*pace.Pacer{}, docs: map[string]Document{}}
}

// pacer returns the pacer of a level, made on first use. The off level has one too: a server's
// 429 or 503 still backs its domain off.
func (pc *pacing) pacer(l pace.Level) *pace.Pacer {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	p := pc.pacers[l]
	if p == nil {
		p = pace.New(pc.cfg(l))
		pc.pacers[l] = p
	}
	return p
}

// levels returns the levels a call waits on: the session's own, then each slower one up to the
// call's override. An override can only slow a call down; a faster one is ignored.
func (pc *pacing) levels(override pace.Level) []pace.Level {
	out := []pace.Level{pc.base}
	for _, l := range []pace.Level{pace.LevelStandard, pace.LevelStrict} {
		if levelRank(l) > levelRank(pc.base) && levelRank(l) <= levelRank(override) {
			out = append(out, l)
		}
	}
	return out
}

// wait blocks until every applicable pacer allows a call of kind to target, and returns the
// combined report.
func (pc *pacing) wait(ctx context.Context, target string, kind pace.Kind, override pace.Level) (pace.Waited, error) {
	var total pace.Waited
	for _, l := range pc.levels(override) {
		w, err := pc.pacer(l).Wait(ctx, target, kind)
		total.Domain, total.Kind = w.Domain, w.Kind
		total.Slept += w.Slept
		total.Budget += w.Budget
		total.Backoff += w.Backoff
		total.Think += w.Think
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// observe records a main-frame document answer and tells every pacer about it.
func (pc *pacing) observe(d network.DocumentResponse) {
	pc.mu.Lock()
	pc.seq++
	pc.docs[d.Tab] = Document{Seq: pc.seq, URL: d.URL, Status: d.Status, Header: d.Header}
	ps := make([]*pace.Pacer, 0, len(pc.pacers)+1)
	for _, p := range pc.pacers {
		ps = append(ps, p)
	}
	pc.mu.Unlock()
	if len(ps) == 0 {
		ps = append(ps, pc.pacer(pc.base))
	}
	for _, p := range ps {
		p.ObserveStatus(d.URL, d.Status, d.Header.Get("Retry-After"))
	}
}

// forget drops what is kept of a closed tab.
func (pc *pacing) forget(tab string) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	delete(pc.docs, tab)
}

// tabBus is the bus the tab tracker publishes to; it tells closed about every tab that closes.
type tabBus struct {
	events.Bus
	closed func(tab string)
}

func (b tabBus) Publish(e events.Event) uint64 {
	if e.Type == tabs.EventTabClosed && e.Tab != "" {
		b.closed(e.Tab)
	}
	if b.Bus == nil {
		return 0
	}
	return b.Bus.Publish(e)
}

func (pc *pacing) docSeq() uint64 {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.seq
}

func (pc *pacing) doc(tab string) (Document, bool) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	d, ok := pc.docs[tab]
	return d, ok
}

// Pace waits until the session's pacing allows a call of kind to target (a URL or a host).
// override may name a slower level for this call only. A slowed call returns the stealth.paced
// notice; a call that would wait too long fails with RATE_LIMITED_LOCAL.
func (b *Browser) Pace(ctx context.Context, target string, kind pace.Kind, override pace.Level) (*action.Notice, error) {
	w, err := b.rt.pace.wait(ctx, target, kind, override)
	if err != nil {
		return nil, err
	}
	return w.Notice(), nil
}

// DocumentSeq returns the sequence number of the session's latest main-frame document answer.
func (b *Browser) DocumentSeq() uint64 { return b.rt.pace.docSeq() }

// LastDocument returns the latest main-frame document answer of a tab.
func (b *Browser) LastDocument(tab string) (Document, bool) { return b.rt.pace.doc(tab) }

// ReportWall publishes a recognised wall on the session's bus, synchronously, and returns the
// event's seq (0 when it was not stored). data is the wall notice's data.
func (b *Browser) ReportWall(tab string, data map[string]any) uint64 {
	raw, err := json.Marshal(data)
	if err != nil || b.rt.svc.bus == nil {
		return 0
	}
	return b.rt.svc.bus.Publish(events.Event{Session: b.rt.id, Tab: tab, Type: EventWall, Data: raw})
}

// paceLevel maps the configured pace.mode onto a level.
func paceLevel(mode string) pace.Level {
	switch mode {
	case "off":
		return pace.LevelOff
	case "strict":
		return pace.LevelStrict
	}
	return pace.LevelStandard
}
