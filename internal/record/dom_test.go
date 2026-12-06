package record

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

// listMasker hides each of its values and their base64 spelling; values can be added later, as
// the service's masker learns secrets while a session runs.
type listMasker struct {
	mu   sync.Mutex
	vals []string
}

func (m *listMasker) add(v string) { m.mu.Lock(); m.vals = append(m.vals, v); m.mu.Unlock() }

func (m *listMasker) MaskString(s string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, v := range m.vals {
		s = strings.ReplaceAll(s, v, "[secret]")
		s = strings.ReplaceAll(s, base64.StdEncoding.EncodeToString([]byte(v)), "[secret]")
	}
	return s
}

// MaskBytes returns b itself when there is nothing to hide, as the service's masker does.
func (m *listMasker) MaskBytes(b []byte) []byte {
	if out := m.MaskString(string(b)); out != string(b) {
		return []byte(out)
	}
	return b
}

func snapshotEvents(text string) json.RawMessage {
	evs := []map[string]any{
		{"type": 4, "timestamp": 1, "data": map[string]any{"href": "https://app.test/", "width": 800, "height": 600}},
		{"type": 2, "timestamp": 2, "data": map[string]any{"node": map[string]any{"type": 0, "childNodes": []any{
			map[string]any{"type": 3, "textContent": text, "id": 3},
			map[string]any{"type": 2, "tagName": "div", "attributes": map[string]any{"data-echo": text}, "childNodes": []any{}, "id": 4},
		}, "id": 1}}},
	}
	b, _ := json.Marshal(evs)
	return b
}

func incEvents(text string) json.RawMessage {
	b, _ := json.Marshal([]map[string]any{{"type": 3, "timestamp": 3, "data": map[string]any{"source": 0, "texts": []any{map[string]any{"id": 3, "value": text}}}}})
	return b
}

// rawDOM returns everything stored under the session's dom folder, decompressed.
func rawDOM(t *testing.T, s *Store, id string) string {
	t.Helper()
	m, ok := s.Find(id)
	if !ok {
		t.Fatal("no recording")
	}
	var out strings.Builder
	paths, _ := domChunks(m.Dir)
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		zr, err := gzip.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(zr)
		f.Close()
		out.Write(b)
	}
	return out.String()
}

func tags(t *testing.T, pg DOMPage) []string {
	t.Helper()
	var out []string
	for _, b := range pg.Batches {
		var l struct {
			Events []struct {
				Type int `json:"type"`
				Data struct {
					Tag string `json:"tag"`
				} `json:"data"`
			} `json:"events"`
		}
		if err := json.Unmarshal(b, &l); err != nil {
			t.Fatalf("line %s: %v", b, err)
		}
		for _, e := range l.Events {
			if e.Type == 5 {
				out = append(out, e.Data.Tag)
			} else {
				out = append(out, map[int]string{2: "full", 3: "inc", 4: "meta"}[e.Type])
			}
		}
	}
	return out
}

func TestDOMAppendMasksAndReads(t *testing.T) {
	m := &listMasker{vals: []string{canary}}
	s := openStore(t, func(o *Options) { o.Masker = m })
	b64 := base64.StdEncoding.EncodeToString([]byte(canary))
	text := "echo " + canary + " b64 " + b64 + ` json "` + canary + `"`
	if r, err := s.AppendDOM(ref, DOMBatch{Tab: "t1", Doc: "d1", Events: snapshotEvents(text)}); err != nil || r != DOMStored {
		t.Fatalf("append = %v %v", r, err)
	}
	if r, err := s.AppendDOM(ref, DOMBatch{Tab: "t1", Doc: "d1", Events: incEvents(canary)}); err != nil || r != DOMStored {
		t.Fatalf("append = %v %v", r, err)
	}
	raw := rawDOM(t, s, ref.ID)
	if strings.Contains(raw, canary) || strings.Contains(raw, b64) {
		t.Errorf("stored in the clear: %s", raw)
	}
	if !strings.Contains(raw, "echo [secret] b64 [secret]") {
		t.Errorf("the page text is not kept whole: %s", raw)
	}
	pg, err := s.ReadDOM(ref.ID, DOMQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(tags(t, pg), ","); got != "meta,full,inc" || pg.Next != 2 || pg.More {
		t.Errorf("read %s next %d more %v", got, pg.Next, pg.More)
	}
	for i := 0; i < 50; i++ {
		if _, err := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: incEvents(strings.Repeat("y", 1000+i*97))}); err != nil {
			t.Fatal(err)
		}
	}
	// Lines handed out are the caller's to keep: each stays whole after the next is read.
	if pg, _ := s.ReadDOM(ref.ID, DOMQuery{MaxBytes: 1 << 30}); len(pg.Batches) != 52 {
		t.Errorf("%d batches", len(pg.Batches))
	} else {
		for _, b := range pg.Batches {
			if !json.Valid(b) {
				t.Fatalf("a batch changed after it was read: %.80s", b)
			}
		}
	}
	// Paging.
	pg, _ = s.ReadDOM(ref.ID, DOMQuery{After: 51, MaxBytes: 1 << 30})
	if len(pg.Batches) != 1 || pg.Next != 52 {
		t.Errorf("after 1: %d batches, next %d", len(pg.Batches), pg.Next)
	}
	pg, _ = s.ReadDOM(ref.ID, DOMQuery{MaxBytes: 1})
	if len(pg.Batches) != 1 || !pg.More || pg.Next != 1 {
		t.Errorf("small page: %d batches, next %d, more %v", len(pg.Batches), pg.Next, pg.More)
	}
	// A secret the masker learns later is hidden on read and export, though stored as it was.
	late := "Later-Learned-Secret-42"
	if _, err := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: incEvents("now " + late)}); err != nil {
		t.Fatal(err)
	}
	m.add(late)
	pg, _ = s.ReadDOM(ref.ID, DOMQuery{})
	if all, _ := json.Marshal(pg); strings.Contains(string(all), late) {
		t.Errorf("read shows a secret learned later: %s", all)
	}
	var buf bytes.Buffer
	man, err := s.Export(context.Background(), ref.ID, &buf, ExportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if man.Contents.DOMTabs != 1 || man.Contents.DOMEvents != 54 {
		t.Errorf("contents %+v", man.Contents)
	}
	zr, _ := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	found := false
	for _, f := range zr.File {
		rc, _ := f.Open()
		b, _ := io.ReadAll(rc)
		rc.Close()
		if bytes.Contains(b, []byte(late)) || bytes.Contains(b, []byte(canary)) {
			t.Errorf("%s holds a secret", f.Name)
		}
		if f.Name == "dom/t1.jsonl" {
			found = true
			if n := bytes.Count(b, []byte("\n")); n != 54 {
				t.Errorf("dom/t1.jsonl has %d events", n)
			}
		}
	}
	if !found {
		t.Error("dom/t1.jsonl not exported")
	}
	if man, _ = s.Export(context.Background(), ref.ID, io.Discard, ExportOptions{NoDOM: true}); man.Contents.DOMTabs != 0 {
		t.Error("NoDOM exported the DOM recording")
	}
	// File modes.
	meta, _ := s.Find(ref.ID)
	if m := permtest.Perm(t, filepath.Join(meta.Dir, "dom")); m != 0o700 {
		t.Errorf("dom folder mode %v", m)
	}
	paths, _ := domChunks(meta.Dir)
	for _, p := range paths {
		if m := permtest.Perm(t, p); m != 0o600 {
			t.Errorf("chunk mode %v", m)
		}
	}
	s.End(ref.ID)
	if st, ok := s.DOMStatusOf(ref.ID); !ok || st.Batches != 53 || st.Events != 54 || st.Bytes == 0 || len(st.Tabs) != 1 {
		t.Errorf("status %+v %v", st, ok)
	}
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: incEvents("x")}); r != DOMClosed {
		t.Errorf("append after end = %v", r)
	}
}

func TestDOMWithheldAndNoRecording(t *testing.T) {
	s := openStore(t, nil)
	if _, _, err := s.Append(ref, &Entry{Tool: "click", OK: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadDOM(ref.ID, DOMQuery{}); action.CodeOf(err) != CodeNotActive {
		t.Errorf("no dom: %v", err)
	}
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: json.RawMessage(`[{"type":2,`)}); r != DOMWithheld {
		t.Errorf("broken batch = %v", r)
	}
	// The tab now waits for a full snapshot.
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: incEvents("a")}); r != DOMDropped {
		t.Errorf("after withheld = %v", r)
	}
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: snapshotEvents("a")}); r != DOMStored {
		t.Errorf("snapshot = %v", r)
	}
	pg, _ := s.ReadDOM(ref.ID, DOMQuery{})
	if got := strings.Join(tags(t, pg), ","); got != "reya.withheld,meta,full" {
		t.Errorf("read %s", got)
	}
}

func TestDOMRateDropsUntilSnapshot(t *testing.T) {
	bus := events.New(events.Config{})
	defer bus.Close()
	now := time.Unix(1_800_000_000, 0)
	s := openStore(t, func(o *Options) {
		o.Bus = bus
		o.DOMRate, o.DOMBurst = 1000, 2000
		o.Now = func() time.Time { return now }
	})
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: snapshotEvents("hello")}); r != DOMStored {
		t.Fatalf("first = %v", r)
	}
	big := incEvents(strings.Repeat("x", 3000))
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: big}); r != DOMDropped {
		t.Errorf("over the rate = %v", r)
	}
	// Tokens are back, but the tab must resync from a snapshot first.
	now = now.Add(5 * time.Second)
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: incEvents("small")}); r != DOMDropped {
		t.Errorf("before resync = %v", r)
	}
	// Another tab is not held back.
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t2", Events: snapshotEvents("other")}); r != DOMStored {
		t.Errorf("other tab = %v", r)
	}
	now = now.Add(5 * time.Second)
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: snapshotEvents("again")}); r != DOMStored {
		t.Errorf("snapshot = %v", r)
	}
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: incEvents("small")}); r != DOMStored {
		t.Errorf("after resync = %v", r)
	}
	// The page's own drops are marked too.
	now = now.Add(5 * time.Second)
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t2", Lost: 7, Events: snapshotEvents("x")}); r != DOMStored {
		t.Errorf("page drop with a snapshot = %v", r)
	}
	pg, _ := s.ReadDOM(ref.ID, DOMQuery{Tab: "t1"})
	if got := strings.Join(tags(t, pg), ","); got != "meta,full,reya.dropped,meta,full,inc" {
		t.Errorf("t1: %s", got)
	}
	// At most one event per quiet period: t1's rate drop, and t2's page drop fifteen seconds later.
	// They are the operator's: agents' readers do not see them.
	if evs, _, _ := bus.ReadSince(events.Filter{Session: ref.ID, Types: []string{EventDOMDropped}, Private: true}, 0, 10); len(evs) != 2 {
		t.Errorf("%d record.dropped events, want 2", len(evs))
	}
	if evs, _, _ := bus.ReadSince(events.Filter{Session: ref.ID, Types: []string{EventDOMDropped}}, 0, 10); len(evs) != 0 {
		t.Errorf("an agent's reader sees %d record.dropped events", len(evs))
	}
	s.End(ref.ID)
	st, _ := s.DOMStatusOf(ref.ID)
	if st.Dropped != 1+1+7 {
		t.Errorf("dropped = %d", st.Dropped)
	}
}

func TestDOMLimitAndGap(t *testing.T) {
	bus := events.New(events.Config{})
	defer bus.Close()
	s := openStore(t, func(o *Options) { o.Bus = bus; o.DOMMaxBytes = 2000 })
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: snapshotEvents("a")}); r != DOMStored {
		t.Fatalf("first = %v", r)
	}
	s.MarkDOM(ref.ID, "", time.Time{}, DOMTagGap, map[string]any{"state": "start"})
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: incEvents("during")}); r != DOMDropped {
		t.Errorf("after a gap without a snapshot = %v", r)
	}
	s.MarkDOM(ref.ID, "", time.Time{}, DOMTagGap, map[string]any{"state": "end"})
	var res DOMResult
	for i := 0; i < 200 && res != DOMLimited; i++ {
		// Incompressible text so the compressed size grows.
		res, _ = s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: snapshotEvents(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{byte(i), byte(i * 7), byte(i * 13)}, 200)) + strings.Repeat(string(rune('a'+i%26)), i))})
	}
	if res != DOMLimited {
		t.Fatal("the size limit was not reached")
	}
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: snapshotEvents("more")}); r != DOMLimited {
		t.Errorf("after the limit = %v", r)
	}
	pg, _ := s.ReadDOM(ref.ID, DOMQuery{MaxBytes: 1 << 30})
	tg := tags(t, pg)
	if len(tg) < 6 || strings.Join(tg[:5], ",") != "meta,full,reya.gap,reya.gap,meta" || tg[len(tg)-1] != "reya.limit" {
		t.Errorf("tags %v", tg)
	}
	if strings.Contains(strings.Join(tg, ","), "during") {
		t.Error("recorded during the gap")
	}
	if evs, _, _ := bus.ReadSince(events.Filter{Session: ref.ID, Types: []string{EventLimit}, Private: true}, 0, 10); len(evs) != 1 {
		t.Errorf("%d record.limit events, want 1", len(evs))
	}
	if evs, _, _ := bus.ReadSince(events.Filter{Session: ref.ID, Types: []string{EventLimit}}, 0, 10); len(evs) != 0 {
		t.Errorf("an agent's reader sees the DOM recording's record.limit")
	}
	st, ok := s.DOMStatusOf(ref.ID)
	if !ok || !st.Limited {
		t.Errorf("status %+v", st)
	}
}

func TestDOMActionMarkersAndOpenChunk(t *testing.T) {
	s := openStore(t, nil)
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: snapshotEvents("a")}); r != DOMStored {
		t.Fatal(r)
	}
	if _, _, err := s.Append(ref, &Entry{Tool: "click", Tab: "t1", OK: true, Targets: []Target{{Desc: `@e1 button "Save"`}}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Append(ref, &Entry{Tool: "fill", Tab: "t1", OK: true, Private: true}); err != nil {
		t.Fatal(err)
	}
	// The chunk is still open (no gzip trailer); reads end at its last whole line.
	pg, err := s.ReadDOM(ref.ID, DOMQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(tags(t, pg), ","); got != "meta,full,reya.action" {
		t.Errorf("tags %s", got)
	}
	if !strings.Contains(string(pg.Batches[1]), `"tool":"click"`) || !strings.Contains(string(pg.Batches[1]), `Save`) {
		t.Errorf("action marker %s", pg.Batches[1])
	}
	// A cut-off chunk (a crash mid-write) is read up to its last whole line.
	m, _ := s.Find(ref.ID)
	paths, _ := domChunks(m.Dir)
	b, _ := os.ReadFile(paths[0])
	cut := filepath.Join(m.Dir, "dom", "000000000099.jsonl.gz")
	if err := os.WriteFile(cut, b[:len(b)-3], 0o600); err != nil {
		t.Fatal(err)
	}
	n := 0
	eachChunkLine(cut, func([]byte) bool { n++; return true })
	if n < 1 {
		t.Errorf("read %d lines of a cut chunk", n)
	}
}

func TestDOMResyncAndTooLarge(t *testing.T) {
	bus := events.New(events.Config{})
	defer bus.Close()
	s := openStore(t, func(o *Options) { o.Bus = bus })
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: snapshotEvents("a")}); r != DOMStored {
		t.Fatalf("first = %v", r)
	}
	// A private pause starting: nothing without a snapshot is kept from now on, in any tab, a tab
	// first seen afterwards included.
	s.ResyncDOM(ref.ID)
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: incEvents("during")}); r != DOMDropped {
		t.Errorf("after a resync = %v", r)
	}
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t2", Events: incEvents("during")}); r != DOMDropped {
		t.Errorf("a new tab after a resync = %v", r)
	}
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t1", Events: snapshotEvents("b")}); r != DOMStored {
		t.Errorf("snapshot = %v", r)
	}
	// A page that gave up on a document too large to snapshot says so once.
	if r, _ := s.AppendDOM(ref, DOMBatch{Tab: "t1", TooLarge: true, Lost: 3, Events: json.RawMessage(`[]`)}); r != DOMDropped {
		t.Errorf("too large = %v", r)
	}
	if strings.Contains(rawDOM(t, s, ref.ID), "during") {
		t.Error("kept a batch sent after the resync")
	}
	evs, _, _ := bus.ReadSince(events.Filter{Session: ref.ID, Types: []string{EventDOMDropped}, Private: true}, 0, 10)
	if len(evs) != 1 || !strings.Contains(string(evs[0].Data), `"reason":"too large"`) {
		t.Errorf("events %v", evs)
	}
}
