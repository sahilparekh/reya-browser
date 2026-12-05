package dashboard

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/record"
)

type plainMasker struct{}

func (plainMasker) MaskString(s string) string { return s }
func (plainMasker) MaskBytes(b []byte) []byte  { return b }

// logBackend is the fake backend with an action log.
type logBackend struct {
	*fakeBackend
	st *record.Store
}

func (b logBackend) Actions(id string, after int64) (record.Page, error) {
	return b.st.Read(id, record.Query{After: after, Last: recentActions})
}

func (b logBackend) ActionThumb(id, file string) ([]byte, error) {
	return b.st.Thumb(id, "thumbs/"+file)
}

func TestSessionActions(t *testing.T) {
	st, err := record.Open(record.Options{Root: filepath.Join(t.TempDir(), "rec"), Masker: plainMasker{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	be := logBackend{&fakeBackend{}, st}
	h := New(Options{Backend: be, Version: "test"})
	srv := httptest.NewServer(h)
	t.Cleanup(func() {
		srv.Close()
		h.Close()
	})
	e := &env{t: t, h: h, be: be.fakeBackend, srv: srv, origin: srv.URL}
	c := e.signIn()

	// Nothing logged yet: an empty log.
	a := e.do("GET", "/ui/api/sessions/work/actions", "", c, true, nil)
	if a.status != 200 || len(a.data["entries"].([]any)) != 0 {
		t.Fatalf("empty: %d %s", a.status, a.body)
	}
	ent := &record.Entry{Tool: "click", OK: true, URLAfter: "https://app.test/?k=SECRETVALUE"}
	ent.SetThumbs(nil, []byte{0xff, 0xd8, 0xff, 0xd9})
	if _, _, err := st.Append(record.SessionRef{ID: "s_1", Name: "work"}, ent); err != nil {
		t.Fatal(err)
	}
	a = e.do("GET", "/ui/api/sessions/work/actions", "", c, true, nil)
	if a.status != 200 || len(a.data["entries"].([]any)) != 1 || a.data["next"].(float64) != 1 {
		t.Fatalf("actions: %d %s", a.status, a.body)
	}
	if strings.Contains(a.body, "SECRETVALUE") {
		t.Fatalf("the answer was not masked: %s", a.body)
	}
	if a = e.do("GET", "/ui/api/sessions/work/actions?after=1", "", c, true, nil); len(a.data["entries"].([]any)) != 0 {
		t.Fatalf("after: %s", a.body)
	}
	if a = e.do("GET", "/ui/api/sessions/work/actions?after=x", "", c, true, nil); a.status != 400 {
		t.Fatalf("bad after: %d", a.status)
	}
	if a = e.do("GET", "/ui/api/sessions/s_1/actions/thumbs/a_000001.after.jpg", "", c, false, nil); a.status != 200 || len(a.body) != 4 {
		t.Fatalf("thumb: %d %q", a.status, a.body)
	}
	if a = e.do("GET", "/ui/api/sessions/s_1/actions/thumbs/a_000009.after.jpg", "", c, false, nil); a.status != 404 {
		t.Fatalf("missing thumb: %d", a.status)
	}
	if a = e.do("GET", "/ui/api/sessions/work/actions", "", nil, true, nil); a.status != 401 {
		t.Fatalf("signed out: %d", a.status)
	}
	// A backend without a log answers 404.
	plain := newEnv(t, false)
	if a = plain.do("GET", "/ui/api/sessions/work/actions", "", plain.signIn(), true, nil); a.status != 404 {
		t.Fatalf("no log: %d", a.status)
	}
}
