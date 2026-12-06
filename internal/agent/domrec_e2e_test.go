package agent

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// domLines reads every batch line of a session's DOM recording.
func domLines(t *testing.T, st *record.Store, id string) []map[string]any {
	t.Helper()
	pg, err := st.ReadDOM(id, record.DOMQuery{MaxBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, b := range pg.Batches {
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("line %s: %v", b, err)
		}
		out = append(out, m)
	}
	return out
}

func waitDOM(t *testing.T, st *record.Store, id, what string, ok func(all string, lines []map[string]any) bool) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := st.ReadDOM(id, record.DOMQuery{}); err == nil {
			lines := domLines(t, st, id)
			b, _ := json.Marshal(lines)
			if ok(string(b), lines) {
				return lines
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("the DOM recording never showed %s", what)
	return nil
}

// tagged returns the custom events with a tag, in order, as (seq, timestamp, payload).
type marker struct {
	seq     int64
	ts      int64
	payload map[string]any
}

func tagged(lines []map[string]any, tag string) []marker {
	var out []marker
	for _, l := range lines {
		evs, _ := l["events"].([]any)
		for _, e := range evs {
			ev, _ := e.(map[string]any)
			if ev["type"] != float64(5) {
				continue
			}
			d, _ := ev["data"].(map[string]any)
			if d["tag"] == tag {
				p, _ := d["payload"].(map[string]any)
				out = append(out, marker{int64(l["seq"].(float64)), int64(ev["timestamp"].(float64)), p})
			}
		}
	}
	return out
}

// A session with DOM recording on: a vault secret typed into a field that the page copies into
// its text, an attribute and base64 is in no stored file and no exported trace in any spelling;
// the recording shows the page and the agent's commands; a private pause leaves a marked gap with
// nothing recorded inside it.
func TestDOMRecordingRealBrowser(t *testing.T) {
	v := recVault(t)
	r := startRigWith(t, func(o *runtime.Options) {
		o.Vault, o.NoVault = v, false
		o.Config.Secrets.Source = runtime.SourceVaultHost
		o.Config.Record.Visual = "dom"
	})
	r.must("open", `{"url":"https://app.test/record/form.html"}`)
	r.must("fill", `{"target":"#email","value":"ana@example.test"}`)
	r.must("fill", `{"target":"#token","value":"<secret>VPASS</secret>"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>VPASS</secret>"}`)
	r.must("click", `{"target":"#save"}`)
	r.must("click", `{"target":"#save"}`)
	_, res := r.call("snapshot", `{}`)
	id := res.Session
	st := r.svc.Recordings()
	lines := waitDOM(t, st, id, "the second save", func(all string, _ []map[string]any) bool {
		return strings.Contains(all, "Saved item 2") && strings.Contains(all, "[secret:VPASS")
	})
	all, _ := json.Marshal(lines)
	for _, want := range []string{"Account settings", "Inside the same-origin frame", `"tool":"click"`, `"tool":"fill"`} {
		if !strings.Contains(string(all), want) {
			t.Errorf("the DOM recording lacks %q", want)
		}
	}
	if acts := tagged(lines, record.DOMTagAction); len(acts) < 5 {
		t.Errorf("%d action markers", len(acts))
	}
	recLeak(t, "the DOM recording as read", all)

	// Private pause on a page that changes ten times a second.
	r.must("open", `{"url":"https://app.test/record/ticker.html"}`)
	waitDOM(t, st, id, "the ticker", func(all string, _ []map[string]any) bool { return strings.Contains(all, "Ticker") })
	op := session.Caller{Owner: "dashboard", Human: true}
	pctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, _, err := r.svc.Manager().Pause(pctx, op, id, session.PauseRequest{By: session.PauseByOperator,
		Kind: session.PauseManual, Reason: "signing in", Private: true}); err != nil {
		t.Fatal(err)
	}
	if d, err := r.svc.DOMRecordingOf(id); err != nil || !d.On {
		t.Errorf("state during the pause: %+v %v", d, err)
	}
	time.Sleep(2 * time.Second)
	if _, err := r.svc.Manager().Resume(pctx, op, id); err != nil {
		t.Fatal(err)
	}
	lines = waitDOM(t, st, id, "a snapshot after the pause", func(_ string, lines []map[string]any) bool {
		gaps := tagged(lines, record.DOMTagGap)
		if len(gaps) < 2 {
			return false
		}
		end := gaps[len(gaps)-1].seq
		for _, l := range lines {
			if int64(l["seq"].(float64)) > end && l["tab"] != record.AllTabs && hasType(l, 2) {
				return true
			}
		}
		return false
	})
	gaps := tagged(lines, record.DOMTagGap)
	start, end := gaps[len(gaps)-2], gaps[len(gaps)-1]
	if start.payload["state"] != "start" || end.payload["state"] != "end" {
		t.Fatalf("gap markers %+v", gaps)
	}
	if end.ts-start.ts < 1500 {
		t.Errorf("the gap is %d ms", end.ts-start.ts)
	}
	inside := 0
	for _, l := range lines {
		seq := int64(l["seq"].(float64))
		evs, _ := l["events"].([]any)
		for _, e := range evs {
			ev := e.(map[string]any)
			ts := int64(ev["timestamp"].(float64))
			if seq > start.seq && seq < end.seq || ev["type"] != float64(5) && ts > start.ts+200 && ts < end.ts-200 {
				inside++
			}
		}
	}
	if inside != 0 {
		t.Errorf("%d events were recorded inside the private pause", inside)
	}
	t.Logf("gap of %d ms between batches %d and %d", end.ts-start.ts, start.seq, end.seq)

	// The operator turns it off and on.
	if d, err := r.svc.SetDOMRecording(pctx, "", false); err == nil {
		t.Errorf("an unknown session: %+v", d)
	}
	if d, err := r.svc.SetDOMRecording(pctx, id, false); err != nil || d.On {
		t.Fatalf("off: %+v %v", d, err)
	}
	if d, err := r.svc.SetDOMRecording(pctx, id, true); err != nil || !d.On {
		t.Fatalf("on: %+v %v", d, err)
	}

	// The operator's export holds the DOM recording; the agent's leaves it out. Neither holds the
	// secret, nor does any file on disk.
	_, res = r.call("record", `{"action":"export"}`)
	if res.IsError() || len(res.Artifacts) != 1 {
		t.Fatalf("export: %+v", res)
	}
	opTrace := filepath.Join(t.TempDir(), "op"+record.TraceExt)
	if _, _, err := st.ExportFile(pctx, id, opTrace, r.svc.TraceOptions(id, false)); err != nil {
		t.Fatal(err)
	}
	for _, trace := range []string{res.Artifacts[0].Path, opTrace} {
		zr, err := zip.OpenReader(trace)
		if err != nil {
			t.Fatal(err)
		}
		var domFiles []string
		for _, f := range zr.File {
			rc, _ := f.Open()
			b, _ := io.ReadAll(rc)
			rc.Close()
			recLeak(t, "trace "+f.Name, b)
			if strings.HasPrefix(f.Name, "dom/") {
				domFiles = append(domFiles, f.Name)
			}
		}
		zr.Close()
		if op := trace == opTrace; op != (len(domFiles) > 0) {
			t.Errorf("trace by the operator %v has DOM files %v", op, domFiles)
		}
	}
	r.must("session", `{"action":"close"}`)
	deadline := time.Now().Add(20 * time.Second)
	for m, _ := st.Find(id); m.Ended == nil && time.Now().Before(deadline); m, _ = st.Find(id) {
		time.Sleep(100 * time.Millisecond)
	}
	chunks := 0
	_ = filepath.WalkDir(st.Root(), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			if d != nil && d.IsDir() {
				if m := permtest.LPerm(t, p); m != 0o700 {
					t.Errorf("%s has mode %v", p, m)
				}
			}
			return err
		}
		b, _ := os.ReadFile(p)
		if strings.HasSuffix(p, ".gz") {
			chunks++
			zr, err := gzip.NewReader(bytes.NewReader(b))
			if err != nil {
				t.Errorf("%s: %v", p, err)
				return nil
			}
			b, _ = io.ReadAll(zr)
		}
		if m := permtest.LPerm(t, p); m != 0o600 {
			t.Errorf("%s has mode %v", p, m)
		}
		recLeak(t, p, b)
		return nil
	})
	if chunks == 0 {
		t.Error("no DOM chunk on disk")
	}
	r.outMu.Lock()
	out := r.out.String()
	r.outMu.Unlock()
	recLeak(t, "agent output", []byte(out))
	if strings.Contains(out, "reya.") || strings.Contains(out, "rrweb") {
		t.Error("the agent saw the DOM recording")
	}
}

// A private pause is acted on when it starts, however briefly it lasts: nothing captured inside
// it is kept. A pause that is not private changes nothing about the recording. The events about
// the DOM recording are the operator's.
func TestDOMRecordingQuickPausesAndEvents(t *testing.T) {
	r := startRigWith(t, func(o *runtime.Options) { o.Config.Record.Visual = "dom" })
	r.must("open", `{"url":"https://app.test/record/ticker.html"}`)
	_, res := r.call("snapshot", `{}`)
	id := res.Session
	st := r.svc.Recordings()
	waitDOM(t, st, id, "the ticker", func(all string, _ []map[string]any) bool { return strings.Contains(all, "Ticker") })
	op := session.Caller{Owner: "dashboard", Human: true}
	pctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	fulls := func(lines []map[string]any) int {
		n := 0
		for _, l := range lines {
			if hasType(l, 2) {
				n++
			}
		}
		return n
	}
	// A pause that is not private, and a takeover of it: the recorders go on as they were. A
	// snapshot taken after the pause started is one the pause caused, unless the recording had a
	// reason of its own for it: the store asks for one after a drop (marked reya.dropped or
	// reya.withheld), and rrweb takes one every two minutes.
	before := fulls(domLines(t, st, id))
	pausedAt := time.Now().UnixMilli()
	if _, _, err := r.svc.Manager().Pause(pctx, op, id, session.PauseRequest{By: session.PauseByOperator, Kind: session.PauseManual, Reason: "look"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := r.svc.Manager().Resume(pctx, op, id); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	lines := domLines(t, st, id)
	if n := fulls(lines); n != before {
		var caused, legit []string
		lastFull, dropped := int64(0), false
		for _, l := range lines {
			if len(tagged([]map[string]any{l}, record.DOMTagDropped)) > 0 || len(tagged([]map[string]any{l}, record.DOMTagWithheld)) > 0 {
				dropped = true
			}
			evs, _ := l["events"].([]any)
			for _, e := range evs {
				ev, _ := e.(map[string]any)
				if ev["type"] != float64(2) {
					continue
				}
				ts := int64(ev["timestamp"].(float64))
				desc := fmt.Sprintf("seq %v at %+d ms (%d ms after the previous one)", l["seq"], ts-pausedAt, ts-lastFull)
				switch {
				case ts < pausedAt:
					legit = append(legit, desc+": before the pause")
				case dropped:
					legit = append(legit, desc+": after a drop")
				case lastFull > 0 && ts-lastFull >= 110_000:
					legit = append(legit, desc+": rrweb's periodic snapshot")
				default:
					caused = append(caused, desc)
				}
				lastFull = ts
			}
		}
		if len(caused) > 0 {
			t.Errorf("a pause that is not private restarted the recording: %d snapshots, then %d; caused by the pause: %v; others: %v",
				before, n, caused, legit)
		} else {
			t.Logf("%d snapshots, then %d, none caused by the pause: %v", before, n, legit)
		}
	}
	if g := tagged(lines, record.DOMTagGap); len(g) != 0 {
		t.Errorf("a pause that is not private left gap markers: %+v", g)
	}
	// Quick private pauses, one after the other.
	for i := 0; i < 3; i++ {
		if _, _, err := r.svc.Manager().Pause(pctx, op, id, session.PauseRequest{By: session.PauseByOperator,
			Kind: session.PauseManual, Reason: "quick", Private: true}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Duration(50+i*100) * time.Millisecond)
		if _, err := r.svc.Manager().Resume(pctx, op, id); err != nil {
			t.Fatal(err)
		}
	}
	// Pauses that follow each other before the recorders resume make one gap.
	lines = waitDOM(t, st, id, "the gaps and a snapshot after them", func(_ string, lines []map[string]any) bool {
		gaps := tagged(lines, record.DOMTagGap)
		if d, err := r.svc.DOMRecordingOf(id); err != nil || d.Suspended || len(gaps) < 2 || len(gaps)%2 != 0 {
			return false
		}
		end := gaps[len(gaps)-1].seq
		for _, l := range lines {
			if int64(l["seq"].(float64)) > end && l["tab"] != record.AllTabs && hasType(l, 2) {
				return true
			}
		}
		return false
	})
	gaps := tagged(lines, record.DOMTagGap)
	for i := 0; i+1 < len(gaps); i += 2 {
		start, end := gaps[i], gaps[i+1]
		if start.payload["state"] != "start" || end.payload["state"] != "end" {
			t.Fatalf("gap markers %+v", gaps)
		}
		for _, l := range lines {
			evs, _ := l["events"].([]any)
			for _, e := range evs {
				ev := e.(map[string]any)
				ts := int64(ev["timestamp"].(float64))
				if ev["type"] != float64(5) && ts > start.ts+50 && ts < end.ts-50 {
					t.Errorf("an event of %d ms after a private pause started (%d ms long) was kept", ts-start.ts, end.ts-start.ts)
				}
			}
		}
	}
	// The operator's readers see the events about the recording; an agent's do not.
	head := r.svc.Bus().Head()
	if _, err := r.svc.SetDOMRecording(pctx, id, false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.SetDOMRecording(pctx, id, true); err != nil {
		t.Fatal(err)
	}
	d, err := r.svc.DOMRecordingOf(id)
	if err != nil {
		t.Fatal(err)
	}
	opEvs, _, _ := r.svc.Bus().ReadSince(events.Filter{Session: d.Session, Types: []string{"record.*"}, Private: true}, head, 100)
	agentEvs, _, _ := r.svc.Bus().ReadSince(events.Filter{Session: d.Session, Types: []string{"record.*"}}, head, 100)
	if len(opEvs) == 0 || len(agentEvs) != 0 {
		t.Errorf("record events: %d for the operator, %d for agents", len(opEvs), len(agentEvs))
	}
}

func hasType(l map[string]any, typ float64) bool {
	evs, _ := l["events"].([]any)
	for _, e := range evs {
		if ev, _ := e.(map[string]any); ev["type"] == typ {
			return true
		}
	}
	return false
}

// A page that rewrites hundreds of nodes every few milliseconds hits the rate limit: events are
// dropped with a marker, the disk use stays near the limit, and the agent's commands are not
// slowed noticeably.
func TestDOMRecordingNoisyPage(t *testing.T) {
	var base []time.Duration
	// Clicks wait for the page to settle, which this page never does: they take about as long as
	// the settle limit either way. A read of the page has no such wait.
	measure := func(r *rig) []time.Duration {
		var out []time.Duration
		for i := 0; i < 12; i++ {
			t0 := time.Now()
			r.must("click", `{"target":"#b"}`)
			out = append(out, time.Since(t0))
			t0 = time.Now()
			r.must("read", `{"target":"#count"}`)
			out = append(out, time.Since(t0))
		}
		t.Logf("%v", out)
		return out
	}
	{
		r := startRigWith(t, nil)
		r.must("open", `{"url":"https://app.test/record/noisy.html"}`)
		time.Sleep(time.Second)
		base = measure(r)
		r.must("session", `{"action":"close"}`)
	}
	r := startRigWith(t, func(o *runtime.Options) {
		o.Config.Record.Visual = "dom"
		o.Config.Record.DOMRateKB = 64
	})
	r.must("open", `{"url":"https://app.test/record/noisy.html"}`)
	time.Sleep(time.Second)
	t0 := time.Now()
	with := measure(r)
	_, res := r.call("snapshot", `{}`)
	id := res.Session
	time.Sleep(3 * time.Second)
	elapsed := time.Since(t0).Seconds()
	st := r.svc.Recordings()
	lines := waitDOM(t, st, id, "a drop marker", func(_ string, lines []map[string]any) bool {
		return len(tagged(lines, record.DOMTagDropped)) > 0
	})
	d, err := r.svc.DOMRecordingOf(id)
	if err != nil {
		t.Fatal(err)
	}
	var raw int64
	for _, l := range lines {
		b, _ := json.Marshal(l["events"])
		raw += int64(len(b))
	}
	med := func(ds []time.Duration) time.Duration {
		var s []time.Duration
		for i := 1; i < len(ds); i += 2 {
			s = append(s, ds[i])
		}
		sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
		return s[len(s)/2]
	}
	clicks := func(ds []time.Duration) time.Duration {
		var s []time.Duration
		for i := 0; i < len(ds); i += 2 {
			s = append(s, ds[i])
		}
		sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
		return s[len(s)/2]
	}
	t.Logf("read median %v without DOM recording, %v with; click median %v / %v; slowest command %v / %v",
		med(base), med(with), clicks(base), clicks(with), maxDur(base), maxDur(with))
	t.Logf("stored %d batches, %d events, %d compressed bytes, %d raw bytes in %.1f s (rate limit 64 KiB/s, burst 4 MiB); %d events dropped",
		d.Batches, d.Events, d.Bytes, raw, elapsed, d.Dropped)
	if d.Dropped == 0 {
		t.Error("nothing was dropped on a page this busy")
	}
	if limit := int64(4<<20) + int64(elapsed*64*1024) + 1<<20; raw > limit {
		t.Errorf("stored %d raw bytes, more than the rate allows (%d)", raw, limit)
	}
	if med(with) > med(base)*2+150*time.Millisecond || clicks(with) > clicks(base)*3/2+500*time.Millisecond {
		t.Errorf("commands slowed: reads %v to %v, clicks %v to %v", med(base), med(with), clicks(base), clicks(with))
	}
}

func maxDur(ds []time.Duration) time.Duration {
	var m time.Duration
	for _, d := range ds {
		m = max(m, d)
	}
	return m
}
