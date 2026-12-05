package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/record"
)

type plainMasker struct{}

func (plainMasker) MaskString(s string) string { return s }
func (plainMasker) MaskBytes(b []byte) []byte  { return b }

type fakeRecordings struct {
	st *record.Store
}

func (f fakeRecordings) Recordings() *record.Store { return f.st }

func (f fakeRecordings) TraceOptions(string, bool) record.ExportOptions {
	return record.ExportOptions{Events: func(_ context.Context, w io.Writer) (int, error) {
		_, err := io.WriteString(w, `{"type":"tab.created"}`+"\n")
		return 1, err
	}}
}

func recordingFixture(t *testing.T) (*fixture, *record.Store) {
	t.Helper()
	st, err := record.Open(record.Options{Root: filepath.Join(t.TempDir(), "recordings"), Masker: plainMasker{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	ref := record.SessionRef{ID: "s_abc234", Name: "work"}
	for i, tool := range []string{"open", "click", "fill"} {
		e := &record.Entry{Tool: tool, OK: true, Args: json.RawMessage(`{"n":` + string(rune('0'+i)) + `}`)}
		if tool == "click" {
			e.SetThumbs(nil, []byte{0xff, 0xd8, 0xff, 0xd9})
		}
		if _, _, err := st.Append(ref, e); err != nil {
			t.Fatal(err)
		}
	}
	f := newFixture(t, func(o *Options) { o.Recordings = fakeRecordings{st} })
	return f, st
}

// The action log routes take the operator token only; agents read their log through the tool.
func TestRecordingRoutesRefuseAgents(t *testing.T) {
	f, _ := recordingFixture(t)
	for _, q := range []req{
		{method: http.MethodGet, path: "/v1/recordings"},
		{method: http.MethodGet, path: "/v1/sessions/work/actions"},
		{method: http.MethodGet, path: "/v1/sessions/work/thumbs/a_000002.after.jpg"},
		{method: http.MethodPost, path: "/v1/sessions/work/export"},
	} {
		q.token = agentTok
		if r := f.do(q); r.status != http.StatusForbidden {
			t.Errorf("agent %s %s: %d %s", q.method, q.path, r.status, r.body)
		}
	}
}

func TestRecordingRoutes(t *testing.T) {
	f, _ := recordingFixture(t)
	r := f.do(req{method: http.MethodGet, path: "/v1/recordings", token: opTok})
	if r.status != 200 || !strings.Contains(r.body, `"s_abc234"`) {
		t.Fatalf("list: %d %s", r.status, r.body)
	}

	r = f.do(req{method: http.MethodGet, path: "/v1/sessions/work/actions?last=2", token: opTok})
	var pg record.Page
	if err := json.Unmarshal(r.env.Data, &pg); err != nil || r.status != 200 {
		t.Fatalf("actions: %d %s", r.status, r.body)
	}
	if len(pg.Entries) != 2 || pg.Entries[0].Tool != "click" || pg.Entries[1].Tool != "fill" || pg.Next != 3 {
		t.Fatalf("page %+v", pg)
	}
	if pg.Entries[0].Thumbs == nil || pg.Entries[0].Thumbs.After == "" {
		t.Fatalf("thumbs %+v", pg.Entries[0])
	}
	r = f.do(req{method: http.MethodGet, path: "/v1/sessions/s_abc234/actions?after=1&limit=1", token: opTok})
	_ = json.Unmarshal(r.env.Data, &pg)
	if len(pg.Entries) != 1 || pg.Entries[0].Seq != 2 || !pg.More {
		t.Fatalf("after/limit page %+v", pg)
	}
	if r := f.do(req{method: http.MethodGet, path: "/v1/sessions/work/actions?last=x", token: opTok}); r.status != 400 {
		t.Errorf("bad last: %d", r.status)
	}

	thumb := strings.TrimPrefix(pg.Entries[0].Thumbs.After, "thumbs/")
	r = f.do(req{method: http.MethodGet, path: "/v1/sessions/work/thumbs/" + thumb, token: opTok})
	if r.status != 200 || r.header.Get("Content-Type") != "image/jpeg" || len(r.body) != 4 {
		t.Fatalf("thumb: %d %q", r.status, r.body)
	}
	if r := f.do(req{method: http.MethodGet, path: "/v1/sessions/work/thumbs/nope.jpg", token: opTok}); r.status != 404 {
		t.Errorf("missing thumb: %d", r.status)
	}

	r = f.do(req{method: http.MethodPost, path: "/v1/sessions/work/export", token: opTok})
	if r.status != 200 || r.header.Get("Content-Type") != "application/zip" ||
		!strings.Contains(r.header.Get("Content-Disposition"), record.TraceExt) {
		t.Fatalf("export: %d %v", r.status, r.header)
	}
	zr, err := zip.NewReader(bytes.NewReader([]byte(r.body)), int64(len(r.body)))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, zf := range zr.File {
		names[zf.Name] = true
	}
	for _, want := range []string{"actions.jsonl", "manifest.json", "events.jsonl", "thumbs/" + thumb} {
		if !names[want] {
			t.Errorf("trace lacks %s: %v", want, names)
		}
	}
	r = f.do(req{method: http.MethodPost, path: "/v1/sessions/work/export?thumbs=false", token: opTok})
	zr, _ = zip.NewReader(bytes.NewReader([]byte(r.body)), int64(len(r.body)))
	for _, zf := range zr.File {
		if strings.HasPrefix(zf.Name, "thumbs/") {
			t.Errorf("thumbs=false kept %s", zf.Name)
		}
	}

	r = f.do(req{method: http.MethodPost, path: "/v1/sessions/other/export", token: opTok})
	if r.status != 404 || r.code() != string(record.CodeUnavailable) {
		t.Errorf("unknown session: %d %s", r.status, r.body)
	}
}

func TestRecordingRoutesWhenOff(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.Recordings = fakeRecordings{} })
	if r := f.do(req{method: http.MethodGet, path: "/v1/recordings", token: opTok}); r.status != 404 || r.code() != string(record.CodeUnavailable) {
		t.Errorf("off: %d %s", r.status, r.body)
	}
	g := newFixture(t, nil)
	if r := g.do(req{method: http.MethodGet, path: "/v1/recordings", token: opTok}); r.status != 501 {
		t.Errorf("none: %d %s", r.status, r.body)
	}
}
