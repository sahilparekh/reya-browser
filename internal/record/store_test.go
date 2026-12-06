package record

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

const canary = "Zq9-Canary-Value-77"

// fakeMasker is no stronger than the service's masker for a secret that was not typed in this
// process: it hides the value whole, and a start of it of six characters or more that is cut short
// and marked with an ellipsis (as MaskClipped does). Other pieces stay as they are.
type fakeMasker struct{}

func (fakeMasker) MaskString(s string) string {
	s = strings.ReplaceAll(s, canary, "[secret:CANARY]")
	for n := len(canary) - 1; n >= 6; n-- {
		s = strings.ReplaceAll(s, canary[:n]+"…", "[secret:CANARY…]")
	}
	return s
}

func (m fakeMasker) MaskBytes(b []byte) []byte { return []byte(m.MaskString(string(b))) }

func leaks(s string) bool {
	for n := len(canary); n >= 4; n-- {
		if strings.Contains(s, canary[:n]) || strings.Contains(s, canary[len(canary)-n:]) {
			return true
		}
	}
	return false
}

func openStore(t *testing.T, mod func(*Options)) *Store {
	t.Helper()
	o := Options{Root: filepath.Join(t.TempDir(), "recordings"), Masker: fakeMasker{}}
	if mod != nil {
		mod(&o)
	}
	s, err := Open(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

var ref = SessionRef{ID: "s_abc234", Name: "work", Profile: "acme"}

func TestAppendReadAndMask(t *testing.T) {
	bus := events.New(events.Config{})
	defer bus.Close()
	s := openStore(t, func(o *Options) { o.Bus = bus })
	step := 0
	entries := []*Entry{
		{Tool: "open", Args: json.RawMessage(`{"url":"https://app.test/?t=` + canary + `"}`), URLAfter: "https://app.test/?t=" + canary, OK: true},
		{Tool: "fill", Args: json.RawMessage(`{"target":"#pw","value":"<secret>APP_PASS</secret>"}`), OK: true,
			Targets: []Target{{Desc: `@e3 textbox "Password"`, Locators: json.RawMessage(`{"css":"#pw","text":"` + canary[:9] + `…"}`)}}},
		{Tool: "click", Parent: "a_000002", Step: &step, OK: false, Error: &Error{Code: "X", Message: "saw " + canary + " twice: " + canary},
			Result: &Result{Text: strings.Repeat("x", 1000) + canary, Notices: []Notice{{Type: "n", Text: canary}}}},
		{Tool: "eval", Args: json.RawMessage(`{"expression":` + "12345" + `,"` + canary + `":1}`), OK: true},
	}
	for i, e := range entries {
		id, _, err := s.Append(ref, e)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"a_000001", "a_000002", "a_000003", "a_000004"}[i]; id != want {
			t.Errorf("id %s, want %s", id, want)
		}
	}
	raw, err := os.ReadFile(filepath.Join(s.Root(), ref.ID, "actions.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if leaks(string(raw)) {
		t.Fatalf("the canary or a piece of it was stored:\n%s", raw)
	}
	if !strings.Contains(string(raw), "<secret>APP_PASS</secret>") {
		t.Error("the placeholder was not stored as written")
	}
	pg, err := s.Read("work", Query{})
	if err != nil || len(pg.Entries) != 4 || pg.Next != 4 {
		t.Fatalf("read by name: %+v %v", pg, err)
	}
	if e := pg.Entries[2]; e.Parent != "a_000002" || e.Step == nil || *e.Step != 0 || len([]rune(e.Result.Text)) > maxResultText+1 {
		t.Errorf("step entry = %+v", e)
	}
	pg, _ = s.Read(ref.ID, Query{Last: 2})
	if len(pg.Entries) != 2 || pg.Entries[0].ID != "a_000003" {
		t.Errorf("last 2 = %+v", pg.Entries)
	}
	pg, _ = s.Read(ref.ID, Query{After: 3})
	if len(pg.Entries) != 1 || pg.Entries[0].ID != "a_000004" {
		t.Errorf("after 3 = %+v", pg.Entries)
	}
	evs, _, _ := bus.ReadSince(events.Filter{Session: ref.ID, Types: []string{EventActionDone}}, 0, 100)
	if len(evs) != 4 {
		t.Fatalf("%d action.done events", len(evs))
	}
	for _, e := range evs {
		if leaks(string(e.Data)) {
			t.Errorf("event leaks: %s", e.Data)
		}
	}
	for _, p := range []string{ref.ID, filepath.Join(ref.ID, "actions.jsonl"), filepath.Join(ref.ID, "meta.json")} {
		fi, err := os.Stat(filepath.Join(s.Root(), p))
		if err != nil {
			t.Fatal(err)
		}
		want := os.FileMode(0o600)
		if fi.IsDir() {
			want = 0o700
		}
		if m := permtest.LPerm(t, filepath.Join(s.Root(), p)); m != want {
			t.Errorf("%s mode %v, want %v", p, m, want)
		}
	}
}

func TestUncheckableArgsAreNotKept(t *testing.T) {
	s := openStore(t, nil)
	if _, _, err := s.Append(ref, &Entry{Tool: "x", Args: json.RawMessage(`{"a":`)}); err != nil {
		t.Fatal(err)
	}
	pg, _ := s.Read(ref.ID, Query{})
	if !strings.Contains(string(pg.Entries[0].Args), "could not be checked") {
		t.Errorf("args = %s", pg.Entries[0].Args)
	}
}

func TestRotationAndLimit(t *testing.T) {
	bus := events.New(events.Config{})
	defer bus.Close()
	s := openStore(t, func(o *Options) { o.MaxFileBytes, o.MaxSessionBytes, o.Bus = 600, 3000, bus })
	big := json.RawMessage(`{"text":"` + strings.Repeat("a", 300) + `"}`)
	var limited error
	n := 0
	for range 40 {
		if _, _, err := s.Append(ref, &Entry{Tool: "fill", Args: big, OK: true}); err != nil {
			limited = err
			break
		}
		n++
	}
	if action.CodeOf(limited) != CodeLimit {
		t.Fatalf("no limit after %d entries: %v", n, limited)
	}
	if _, _, err := s.Append(ref, &Entry{Tool: "x"}); action.CodeOf(err) != CodeLimit {
		t.Errorf("after the limit: %v", err)
	}
	parts := logParts(filepath.Join(s.Root(), ref.ID))
	if len(parts) < 3 {
		t.Errorf("no rotation: %v", parts)
	}
	pg, err := s.Read(ref.ID, Query{})
	if err != nil || len(pg.Entries) != n {
		t.Errorf("read %d of %d across parts: %v", len(pg.Entries), n, err)
	}
	for i, e := range pg.Entries {
		if e.Seq != int64(i+1) {
			t.Fatalf("entry %d has seq %d", i, e.Seq)
		}
	}
	evs, _, _ := bus.ReadSince(events.Filter{Session: ref.ID, Types: []string{EventLimit}}, 0, 10)
	if len(evs) != 1 {
		t.Errorf("%d record.limit events", len(evs))
	}
}

func TestEndListAndSweep(t *testing.T) {
	// The store's sweeper reads the clock from its own goroutine.
	var clock atomic.Pointer[time.Time]
	setNow := func(t time.Time) { clock.Store(&t) }
	setNow(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	s := openStore(t, func(o *Options) { o.Retention = 7 * 24 * time.Hour; o.Now = func() time.Time { return *clock.Load() } })
	if _, _, err := s.Append(ref, &Entry{Tool: "open"}); err != nil {
		t.Fatal(err)
	}
	other := SessionRef{ID: "s_zzz777", Name: "old"}
	if _, _, err := s.Append(other, &Entry{Tool: "open"}); err != nil {
		t.Fatal(err)
	}
	s.End(other.ID)
	// A command that finishes just after its session ended (the close) still goes to its log.
	if _, _, err := s.Append(other, &Entry{Tool: "session", Action: "close"}); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.Find(other.ID); m.Entries != 2 || m.Ended == nil || strings.HasSuffix(m.Dir, ".2") || m.Live {
		t.Errorf("late entry: %+v", m)
	}
	if pg, _ := s.Read(other.ID, Query{}); len(pg.Entries) != 2 || pg.Entries[1].Action != "close" {
		t.Errorf("late entry not read back: %+v", pg)
	}
	// Later, the id gets a new log in a new directory.
	setNow(clock.Load().Add(2 * lateWindow))
	if _, _, err := s.Append(other, &Entry{Tool: "open"}); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.Find(other.ID); !strings.HasSuffix(m.Dir, ".2") {
		t.Errorf("a second log for an ended id went to %s", m.Dir)
	}
	s.End(other.ID)
	list := s.List()
	if len(list) != 3 {
		t.Fatalf("list = %+v", list)
	}
	live := 0
	for _, m := range list {
		if m.Live {
			live++
		}
	}
	if live != 1 {
		t.Errorf("%d live recordings", live)
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	for _, m := range list {
		if m.Session == other.ID {
			for _, p := range []string{m.Dir, filepath.Join(m.Dir, "meta.json"), filepath.Join(m.Dir, "actions.jsonl"), filepath.Join(m.Dir, "thumbs")} {
				_ = os.Chtimes(p, old, old)
			}
		}
	}
	setNow(time.Now())
	if n := s.Sweep(); n != 2 {
		t.Errorf("swept %d, want 2", n)
	}
	if _, ok := s.Find(ref.ID); !ok {
		t.Error("the live recording was swept")
	}
}

func TestExport(t *testing.T) {
	s := openStore(t, nil)
	e := &Entry{Tool: "click", OK: true}
	e.SetThumbs([]byte("\xff\xd8before"), []byte("\xff\xd8after"))
	if _, _, err := s.Append(ref, e); err != nil {
		t.Fatal(err)
	}
	if e.Thumbs == nil || e.Thumbs.After != "thumbs/a_000001.after.jpg" {
		t.Fatalf("thumbs = %+v", e.Thumbs)
	}
	if b, err := s.Thumb(ref.ID, e.Thumbs.After); err != nil || string(b) != "\xff\xd8after" {
		t.Errorf("thumb = %q %v", b, err)
	}
	if _, err := s.Thumb(ref.ID, "../meta.json"); err == nil {
		t.Error("a path outside thumbs was served")
	}
	var buf bytes.Buffer
	man, err := s.Export(context.Background(), ref.ID, &buf, ExportOptions{Version: "test",
		Network: func(_ context.Context, w io.Writer) (int, error) {
			_, err := io.WriteString(w, `{"log":{"version":"1.2","entries":[]}}`)
			return 0, err
		},
		Events: func(_ context.Context, w io.Writer) (int, error) { _, err := io.WriteString(w, "{}\n"); return 1, err },
	})
	if err != nil {
		t.Fatal(err)
	}
	if man.Contents.Actions != 1 || man.Contents.Thumbs != 2 || man.Contents.Events != 1 || !man.Masked {
		t.Errorf("manifest = %+v", man)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	for _, want := range []string{"manifest.json", "actions.jsonl", "network.har", "events.jsonl", "thumbs/a_000001.after.jpg", "thumbs/a_000001.before.jpg"} {
		if !names[want] {
			t.Errorf("%s missing from %v", want, names)
		}
	}
	for name := range man.Files {
		if !names[name] {
			t.Errorf("manifest lists %s, which is not in the zip", name)
		}
	}

	if _, err := s.Export(context.Background(), ref.ID, io.Discard, ExportOptions{MaxBytes: 100}); action.CodeOf(err) != CodeTraceTooLarge {
		t.Errorf("small limit: %v", err)
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "t"+TraceExt)
	if _, n, err := s.ExportFile(context.Background(), "work", out, ExportOptions{}); err != nil || n == 0 {
		t.Fatalf("export file: %d %v", n, err)
	}
	if m := permtest.Perm(t, out); m != 0o600 {
		t.Errorf("trace mode %v", m)
	}
	if _, _, err := s.ExportFile(context.Background(), "work", out, ExportOptions{}); action.CodeOf(err) != CodeExportPathDenied {
		t.Errorf("overwrite: %v", err)
	}
	if _, _, err := s.ExportFile(context.Background(), "work", filepath.Join(dir, "nope", "t.zip"), ExportOptions{}); action.CodeOf(err) != CodeExportPathDenied {
		t.Errorf("missing folder: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".reyatrace-*")); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
	if _, err := s.Export(context.Background(), "nobody", io.Discard, ExportOptions{}); action.CodeOf(err) != CodeUnavailable {
		t.Errorf("unknown session: %v", err)
	}
	var ae *action.Error
	if _, err := s.Read("nobody", Query{}); !errors.As(err, &ae) || ae.Hint == "" {
		t.Errorf("unknown session read: %v", err)
	}
}

func TestSourceOf(t *testing.T) {
	for owner, want := range map[string]string{"mcp:claude:1:2": SourceMCP, "api:x:1:1": SourceREST, "cli:12": SourceCLI,
		"dashboard": SourceDashboard, "daemon": SourceDaemon, "review:x": SourceOther} {
		if got := SourceOf(owner); got != want {
			t.Errorf("%s → %s, want %s", owner, got, want)
		}
	}
}
