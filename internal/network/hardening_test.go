package network

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/network/console"
)

// The network Redactor plugs into console capture as its URL redactor.
var _ console.Redactor = NewRedactor(RedactRules{}, nil)

func TestDroppedEventsArePublished(t *testing.T) {
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	clock := time.Unix(1_700_000_000, 0)
	r := New(Config{Bus: bus, Session: "s_test", Limits: Limits{MaxEntries: 2}, Now: func() time.Time { return clock }})
	for i := 0; i < 7; i++ {
		addEntry(r, nil)
	}
	// The first drop is reported at once; later ones wait out the second.
	if got := busData(bus, "network.dropped"); len(got) != 1 || got[0]["entries"] != 1.0 {
		t.Fatalf("first report %v", got)
	}
	r.Close() // flushes what is pending
	var total float64
	for _, d := range busData(bus, "network.dropped") {
		total += d["entries"].(float64)
		if d["count"].(float64) < d["entries"].(float64) {
			t.Fatalf("count below entries: %v", d)
		}
	}
	if total != 5 {
		t.Fatalf("dropped entries reported %v, want 5", total)
	}
	if st := r.Stats(); st.Store.Evicted != 5 {
		t.Fatalf("stats evicted %d", st.Store.Evicted)
	}
}

func TestRouterAnswersExactlyOnceOnTimeout(t *testing.T) {
	g := newRig(t, Config{})
	router := NewRouter(RouterConfig{Recorder: g.rec, PausedTimeout: 100 * time.Millisecond})
	t.Cleanup(router.Close)
	if err := router.Attach(g.ctx, g.page, "t1"); err != nil {
		t.Fatal(err)
	}
	late := make(chan error, 1)
	// A handler that overruns its deadline and then tries to answer anyway.
	if _, err := router.Register(g.ctx, &Handler{
		Name:     "slow",
		Patterns: []RequestPattern{{URLPattern: "*/slow*"}},
		Handle: func(ctx context.Context, p *Paused) bool {
			<-ctx.Done()
			late <- p.Fulfill(context.Background(), 200, nil, []byte("late"))
			return true
		},
	}); err != nil {
		t.Fatal(err)
	}
	rg := &routerRig{rig: g, router: router}
	rg.paused("T1", "https://app.test/slow", "GET", "Fetch", nil)
	if a := rg.answer("T1"); a.Method != "Fetch.continueRequest" {
		t.Fatalf("answered with %s", a.Method)
	}
	select {
	case err := <-late:
		if err == nil {
			t.Fatal("a second answer was sent after the timeout")
		}
	case <-g.ctx.Done():
		t.Fatal("handler never returned")
	}
	router.Close()
	n := 0
	for _, r := range g.fake.Requests() {
		var p struct {
			RequestID string `json:"requestId"`
		}
		_ = r.Decode(&p)
		if p.RequestID == "T1" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("T1 answered %d times: %v", n, g.fake.Methods())
	}
}

func TestRouterCloseClearsBlockedURLs(t *testing.T) {
	g := newRouterRig(t)
	if _, err := g.router.SetBlockedURLs(g.ctx, []string{"*://ads.test/*"}, false); err != nil {
		t.Fatal(err)
	}
	before := g.fake.Count("Network.setBlockedURLs")
	g.router.Close()
	if g.fake.Count("Network.setBlockedURLs") != before+1 {
		t.Fatalf("blocked URLs not cleared on close: %v", g.fake.Methods())
	}
	reqs := g.fake.Requests()
	var p struct {
		URLPatterns []any `json:"urlPatterns"`
	}
	for _, r := range reqs {
		if r.Method == "Network.setBlockedURLs" {
			_ = r.Decode(&p)
		}
	}
	if len(p.URLPatterns) != 0 {
		t.Fatalf("last list %v", p.URLPatterns)
	}
}

func TestRuleWarningsAndCaps(t *testing.T) {
	g := newRouterRig(t)
	info, err := g.router.AddRule(g.ctx, RuleSpec{URL: "/api/", Do: DoBlock})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(info.Warnings, "\n"), "pauses every request") {
		t.Fatalf("regex without types: %v", info.Warnings)
	}
	info, err = g.router.AddRule(g.ctx, RuleSpec{Method: "POST", Do: DoBlock})
	if err != nil || !strings.Contains(strings.Join(info.Warnings, "\n"), "pauses every request") {
		t.Fatalf("method-only rule: %v %v", info.Warnings, err)
	}
	if err := g.router.RemoveRule(g.ctx, "all"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < MaxRules; i++ {
		if _, err := g.router.AddRule(g.ctx, RuleSpec{URL: "**/x", Types: []string{"image"}, Do: DoBlock}); err != nil {
			t.Fatalf("rule %d: %v", i, err)
		}
	}
	if _, err := g.router.AddRule(g.ctx, RuleSpec{URL: "**/x", Do: DoBlock}); action.CodeOf(err) != CodeRuleInvalid {
		t.Fatalf("over the cap: %v", err)
	}
}

func TestAdHostsSpareLoginAndVendorSites(t *testing.T) {
	hosts := map[string]bool{}
	for _, h := range AdHosts() {
		hosts[h] = true
	}
	for _, h := range []string{"facebook.net", "connect.facebook.net", "facebook.com", "criteo.com", "taboola.com",
		"outbrain.com", "hotjar.com", "fullstory.com", "mixpanel.com", "amplitude.com", "doubleverify.com"} {
		if hosts[h] {
			t.Errorf("%s is listed", h)
		}
	}
}

func TestBoundedMapDeleteAndBytes(t *testing.T) {
	b := newBoundedMap[int](3)
	b.put("a", 1)
	b.put("b", 2)
	b.delete("a")
	b.put("a", 3) // re-added: must not be evicted by its stale position
	b.put("c", 4)
	if _, ok := b.get("a"); !ok || len(b.order) != 3 {
		t.Fatalf("order %v map %v", b.order, b.m)
	}
	b.put("d", 5)
	if _, ok := b.get("b"); ok {
		t.Fatal("oldest key kept")
	}
	if _, ok := b.get("a"); !ok {
		t.Fatal("re-added key evicted before older keys")
	}
	sized := newBoundedMap[int](100)
	sized.maxBytes = 10
	sized.putSized("x", 1, 6)
	sized.putSized("y", 2, 6)
	if _, ok := sized.get("x"); ok || sized.bytes != 6 || sized.evicted != 1 {
		t.Fatalf("byte budget: %v bytes %d evicted %d", sized.m, sized.bytes, sized.evicted)
	}
	sized.putSized("y", 2, 2) // replacing a key replaces its size
	if sized.bytes != 2 {
		t.Fatalf("bytes %d", sized.bytes)
	}
}

func TestOrphanExtraInfoBoundedByBytes(t *testing.T) {
	g := newRig(t, Config{})
	big := strings.Repeat("v", 4<<10)
	hs := map[string]any{}
	for i := 0; i < 64; i++ {
		hs["H"+string(rune('a'+i%26))+string(rune('a'+i/26))] = big
	}
	for i := 0; i < 24; i++ { // about 6 MiB of headers, over the 4 MiB budget
		g.emit("S1", "Network.requestWillBeSentExtraInfo", map[string]any{"requestId": "O" + string(rune('A'+i)), "headers": hs})
	}
	g.flush("S1")
	g.rec.mu.Lock()
	bytes, n := g.rec.orphans.bytes, len(g.rec.orphans.m)
	g.rec.mu.Unlock()
	if bytes > maxOrphanBytes || n == 24 {
		t.Fatalf("orphans hold %d bytes in %d keys", bytes, n)
	}
	if st := g.rec.Stats(); st.Store.OrphansDropped == 0 {
		t.Fatal("orphan drops not reported")
	}
}

func TestHARTotalBodyBudget(t *testing.T) {
	dir := t.TempDir()
	g := newRig(t, Config{ExportDir: dir})
	g.fake.Handle("Network.getResponseBody", fakeBody(strings.Repeat("x", 1000)))
	for _, id := range []string{"A", "B", "C"} {
		g.emit("S1", "Network.requestWillBeSent", request(id, "GET", "https://app.test/"+id, "XHR", nil))
		g.emit("S1", "Network.responseReceived", response(id, 200, "text/plain", nil, nil))
		g.emit("S1", "Network.loadingFinished", finished(id, 100.1, 1000))
	}
	g.waitUntil("bodies", func() bool {
		for _, id := range []string{"r1", "r2", "r3"} {
			if e, err := g.rec.Get(id); err != nil || e.RespBody == nil || e.RespBody.State != BodyStored {
				return false
			}
		}
		return true
	})
	res, err := g.rec.ExportHAR(g.ctx, &Filter{}, HAROptions{MaxTotalBodyBytes: 2500})
	if err != nil {
		t.Fatal(err)
	}
	if res.BodyBytes != 2000 || res.OverBudget != 1 || !strings.Contains(res.Note, "budget") || res.Entries != 3 {
		t.Fatalf("result %+v", res)
	}
	raw, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	validateHAR(t, raw)
	var h HAR
	if err := json.Unmarshal(raw, &h); err != nil {
		t.Fatal(err)
	}
	if len(h.Log.Entries) != 3 || h.Log.Entries[2].Response.Content.Text != "" ||
		!strings.Contains(h.Log.Entries[2].Response.Content.Comment, "budget") {
		t.Fatalf("third entry %+v", h.Log.Entries[2].Response.Content)
	}
	if filepath.Dir(res.Path) != mustEval(t, dir) {
		t.Fatalf("path %s", res.Path)
	}
}

func TestRejectedExportCreatesNothing(t *testing.T) {
	dir := t.TempDir()
	exp := filepath.Join(dir, "exports")
	g := newRig(t, Config{ExportDir: exp})
	if _, err := g.rec.ExportHAR(g.ctx, &Filter{}, HAROptions{Path: filepath.Join(dir, "elsewhere", "x.har")}); err == nil {
		t.Fatal("outside path accepted")
	}
	if _, err := g.rec.SaveBody(g.ctx, "r1", "relative.bin"); err == nil {
		t.Fatal("relative path accepted")
	}
	if _, err := os.Stat(exp); !os.IsNotExist(err) {
		t.Fatalf("export dir created for a rejected path: %v", err)
	}
}

// Late secrets are masked in notices, summaries and the Location header, and
// URL-valued headers are redacted at capture.
func TestMaskerOnNoticesAndSummaries(t *testing.T) {
	m := &lateMasker{}
	g := newRig(t, Config{Masker: m})
	g.emit("S1", "Network.requestWillBeSent", request("R1", "GET", "https://app.test/a", "XHR", map[string]any{
		"initiator": map[string]any{"type": "script", "stack": map[string]any{"callFrames": []any{
			map[string]any{"functionName": "f", "url": "https://app.test/LATESECRET.js", "lineNumber": 1, "columnNumber": 1}}}}}))
	g.emit("S1", "Network.responseReceived", response("R1", 302, "text/html",
		map[string]any{"Location": "/next/LATESECRET?token=TOKENVALUE"}, map[string]any{}))
	g.emit("S1", "Network.loadingFinished", finished("R1", 100.1, 1))
	g.emit("S1", "Network.requestWillBeSent", request("R2", "GET", "https://app.test/b", "XHR", nil))
	g.emit("S1", "Network.loadingFailed", map[string]any{"requestId": "R2", "timestamp": 100.2, "errorText": "net::ERR_FAILED LATESECRET", "type": "XHR"})
	g.flush("S1")
	m.set("LATESECRET")
	line, _ := g.rec.Notice(0, NoticesAll)
	raw, _ := json.Marshal(g.rec.List(&Filter{}))
	e, _ := g.rec.Get("r1")
	ej, _ := json.Marshal(e)
	all := line + string(raw) + string(ej)
	for _, s := range []string{"LATESECRET", "TOKENVALUE"} {
		if strings.Contains(all, s) {
			t.Errorf("%s leaked:\n%s", s, all)
		}
	}
	if res := g.rec.List(&Filter{Q: "latesecret"}); res.Total != 0 {
		t.Errorf("q= matched a masked value")
	}
}
