package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/runtime"
)

type fakeDOMRecordings struct {
	fakeRecordings
	on *bool
}

func (f fakeDOMRecordings) DOMRecordingOf(ref string) (runtime.DOMRecording, error) {
	if ref != "work" {
		return runtime.DOMRecording{}, action.New(record.CodeNotActive, "not running", "")
	}
	return runtime.DOMRecording{Session: "s_abc234", On: *f.on}, nil
}

func (f fakeDOMRecordings) SetDOMRecording(_ context.Context, ref string, on bool) (runtime.DOMRecording, error) {
	if ref != "work" {
		return runtime.DOMRecording{}, action.New(record.CodeNotActive, "not running", "")
	}
	*f.on = on
	return f.DOMRecordingOf(ref)
}

func TestDOMRecordingRoutes(t *testing.T) {
	st, err := record.Open(record.Options{Root: filepath.Join(t.TempDir(), "recordings"), Masker: plainMasker{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	ref := record.SessionRef{ID: "s_abc234", Name: "work"}
	snap := json.RawMessage(`[{"type":4,"timestamp":1,"data":{"href":"https://app.test/"}},{"type":2,"timestamp":2,"data":{"node":{"type":0,"id":1,"childNodes":[]}}}]`)
	if _, err := st.AppendDOM(ref, record.DOMBatch{Tab: "t1", Events: snap}); err != nil {
		t.Fatal(err)
	}
	on := false
	f := newFixture(t, func(o *Options) { o.Recordings = fakeDOMRecordings{fakeRecordings{st}, &on} })

	for _, q := range []req{
		{method: http.MethodGet, path: "/v1/sessions/work/recording"},
		{method: http.MethodPost, path: "/v1/sessions/work/recording", body: `{"dom":true}`},
		{method: http.MethodGet, path: "/v1/sessions/work/dom"},
	} {
		q.token = agentTok
		if r := f.do(q); r.status != http.StatusForbidden {
			t.Errorf("agent %s %s: %d", q.method, q.path, r.status)
		}
	}
	r := f.do(req{method: http.MethodPost, path: "/v1/sessions/work/recording", body: `{"dom":true}`, token: opTok})
	if r.status != 200 || !on || !strings.Contains(r.body, `"on":true`) {
		t.Errorf("turn on: %d %s", r.status, r.body)
	}
	for _, body := range []string{`{}`, `{"dom":"yes"}`, `{"dom":true,"x":1}`} {
		if r := f.do(req{method: http.MethodPost, path: "/v1/sessions/work/recording", body: body, token: opTok}); r.status != 400 {
			t.Errorf("body %s: %d", body, r.status)
		}
	}
	if r := f.do(req{method: http.MethodGet, path: "/v1/sessions/other/recording", token: opTok}); r.status != 409 || r.code() != string(record.CodeNotActive) {
		t.Errorf("not running: %d %s", r.status, r.body)
	}
	r = f.do(req{method: http.MethodGet, path: "/v1/sessions/work/dom?tab=t1", token: opTok})
	var pg record.DOMPage
	if err := json.Unmarshal(r.env.Data, &pg); err != nil || r.status != 200 || len(pg.Batches) != 1 || pg.Next != 1 {
		t.Fatalf("dom: %d %s", r.status, r.body)
	}
	if r := f.do(req{method: http.MethodGet, path: "/v1/sessions/work/dom?after=-1", token: opTok}); r.status != 400 {
		t.Errorf("bad after: %d", r.status)
	}
	r = f.do(req{method: http.MethodPost, path: "/v1/sessions/work/export?dom=false", token: opTok})
	if r.status != 200 || strings.Contains(r.body, "dom/t1.jsonl") {
		t.Errorf("dom=false export: %d", r.status)
	}
	r = f.do(req{method: http.MethodPost, path: "/v1/sessions/work/export", token: opTok})
	if r.status != 200 || !strings.Contains(r.body, "dom/t1.jsonl") {
		t.Errorf("export lacks the DOM recording: %d", r.status)
	}
	// A backend without DOM recording.
	g := newFixture(t, func(o *Options) { o.Recordings = fakeRecordings{st} })
	if r := g.do(req{method: http.MethodGet, path: "/v1/sessions/work/recording", token: opTok}); r.status != 501 {
		t.Errorf("no DOM backend: %d", r.status)
	}
}
