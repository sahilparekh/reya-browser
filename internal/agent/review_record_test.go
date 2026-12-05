package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// rrFiles returns every file of the recordings directory, by path.
func rrFiles(t *testing.T, root string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			t.Error(rerr)
			return nil
		}
		out[p] = b
		return nil
	})
	return out
}

// The locator bundle cuts text, labels, placeholders, aria labels, test ids and frame addresses
// with a plain slice (no "…"), in the page, before the store masks them. A secret whose start
// falls just before the cut is no longer whole, and without an ellipsis the masker has no reason
// to look for a start of a value: the first characters of a secret the page shows (but that was
// never typed in this process, so no start or end of it is known to the fragment masker) reach
// actions.jsonl and every trace exported from it.
func TestReviewLocatorTextCutLeaksSecretStart(t *testing.T) {
	r := startRig(t)
	// 68 characters before the secret: the bundle keeps 80, so 12 characters of it.
	prefix := "API key " + strings.Repeat("k", 59) + " "
	if len(prefix) != 68 {
		t.Fatalf("prefix is %d characters", len(prefix))
	}
	r.svcSite.HandleFunc("app.test", "GET /agent-review/key", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>Keys</title><button id="k" type="button">%s%s</button>`, prefix, reviewPass)
	})
	r.must("open", `{"url":"https://app.test/agent-review/key"}`)
	r.must("click", `{"target":"#k"}`)
	st := r.svc.Recordings()
	if st == nil {
		t.Fatal("no store")
	}
	start := reviewPass[:12]
	found := false
	for p, b := range rrFiles(t, st.Root()) {
		if strings.Contains(string(b), reviewPass) {
			t.Errorf("%s holds the whole secret", p)
		}
		if i := strings.Index(string(b), start); i >= 0 {
			found = true
			t.Errorf("%s holds the first 12 characters of the secret: …%s…", p, b[max(0, i-30):min(len(b), i+20)])
		}
	}
	if !found {
		t.Log("no start of the secret on disk")
	}
}

// A call that is refused because another agent holds the session (it never reached the browser)
// is still logged in that session's action log, under the session's size cap. Any agent that can
// name a session can therefore fill its recording: after a few refused calls with large
// arguments the holder's own commands are no longer logged (RECORDING_LIMIT), and the log holds
// entries of a caller that had no access to the session.
func TestReviewRefusedCallsFillAnotherSessionsLog(t *testing.T) {
	r := startRigWith(t, func(o *runtime.Options) { o.Config.Record.MaxSessionMB = 1 })
	r.must("session", `{"action":"create","name":"victim"}`)
	_, res := r.call("open", `{"url":"https://app.test/agent-review/form","session":"victim"}`)
	if res.IsError() {
		t.Fatalf("open: %+v", res.Error)
	}
	victim := res.Session

	// Another agent, which does not hold the session, sends big fills to it; each is refused.
	const intruder = "review:intruder"
	ictx := WithCaller(context.Background(), session.Caller{Owner: intruder})
	fields := map[string]string{}
	for i := range 100 {
		fields[fmt.Sprintf("#f%03d", i)] = strings.Repeat("z", 2000)
	}
	args, _ := json.Marshal(map[string]any{"session": "victim", "fields": fields})
	refused := 0
	for range 6 {
		ctx, cancel := context.WithTimeout(ictx, 30*time.Second)
		ir := r.reg.Invoke(ctx, &tools.Call{Tool: "fill", Args: args, Owner: intruder})
		cancel()
		if ir.IsError() {
			if refused == 0 {
				t.Logf("refused: %s", ir.Error.Code)
			}
			refused++
		}
	}
	if refused != 6 {
		t.Fatalf("the intruder's fills were not refused (%d of 6)", refused)
	}

	st := r.svc.Recordings()
	pg, err := st.Read(victim, record.Query{})
	if err != nil {
		t.Fatal(err)
	}
	theirs := 0
	for _, e := range pg.Entries {
		if e.Caller == intruder {
			theirs++
		}
	}
	if theirs > 0 {
		t.Errorf("the victim session's log holds %d entries of a caller that was refused access", theirs)
	}
	// The holder's own command after that.
	r.must("snapshot", `{"session":"victim"}`)
	pg, _ = st.Read(victim, record.Query{Last: 1})
	if len(pg.Entries) != 1 || pg.Entries[0].Tool != "snapshot" {
		last := "none"
		if len(pg.Entries) == 1 {
			last = pg.Entries[0].Tool + " by " + pg.Entries[0].Caller
		}
		t.Errorf("the holder's snapshot was not logged (last entry: %s): the refused calls used up the session's recording", last)
	}
}
