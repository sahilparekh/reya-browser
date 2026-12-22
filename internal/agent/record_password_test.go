package agent

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/record/replay"
	"github.com/sahilparekh/reya-browser/internal/runtime"
)

func TestHidePasswords(t *testing.T) {
	pw := map[string]bool{"abc": true, "1234": true, "password": true}
	for in, want := range map[string]string{
		`{"target":"abc","value":"abc"}`:                               `{"target":"abc","value":"[secret:typed]"}`,
		`{"target":"#p","value":1234,"timeout_ms":1234}`:               `{"target":"#p","timeout_ms":1234,"value":"[secret:typed]"}`,
		`{"fields":{"@e1":"ana","@e2":"password"}}`:                    `{"fields":{"@e1":"ana","@e2":"[secret:typed]"}}`,
		`{"fields":[{"target":"abc","value":"abc"}]}`:                  `{"fields":[{"target":"abc","value":"[secret:typed]"}]}`,
		`{"steps":[{"tool":"act","args":{"text":"abc","tab":"abc"}}]}`: `{"steps":[{"args":{"tab":"abc","text":"[secret:typed]"},"tool":"act"}]}`,
	} {
		if got := string(hidePasswords(json.RawMessage(in), pw)); got != want {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
	}
	if in := `{"value":"abc"}`; string(hidePasswords(json.RawMessage(in), nil)) != in {
		t.Error("changed without a password")
	}
}

// A password an agent types as plain text is kept nowhere: not in the arguments of the call that
// typed it, not where the page shows it again, not in a trace, a saved network log or a script.
func TestRecordingHidesPlainPassword(t *testing.T) {
	const pass, second, short = "hunter2-Secret!&x", "Other/Pass=77", "q7z"
	r := startRigWith(t, func(o *runtime.Options) {
		o.Config.Record.KeepNetwork = "bodies"
	})
	r.must("open", `{"url":"https://app.test/agent-review/echo"}`)
	r.must("fill", `{"target":"#user","value":"ana"}`)
	r.must("fill", `{"target":"#pw","value":"`+pass+`"}`)
	r.must("click", `{"target":"#echo"}`)
	r.must("fill", `{"fields":{"#user":"bea","#pw":"`+second+`"}}`)
	r.must("batch", `{"steps":[{"tool":"fill","args":{"target":"#pw","value":"`+short+`"}},{"tool":"fill","args":{"target":"#pw","value":""}},{"tool":"act","args":{"action":"type","target":"#pw","text":"`+pass+`"}},{"tool":"click","args":{"target":"#echo"}}]}`)
	time.Sleep(300 * time.Millisecond) // the page's own request
	_, res := r.call("record", `{"action":"export"}`)
	if res.IsError() || len(res.Artifacts) != 1 {
		t.Fatalf("export: %+v", res)
	}

	leak := func(where string, b []byte) {
		t.Helper()
		for _, s := range []string{pass, url.QueryEscape(pass), "hunter2", "aHVudGVyMi1TZWNyZXQh", second, url.QueryEscape(second), `"` + short + `"`} {
			if bytes.Contains(b, []byte(s)) {
				t.Errorf("%s holds %q", where, s)
			}
		}
	}
	zr, err := zip.OpenReader(res.Artifacts[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		leak("trace "+f.Name, b)
		if f.Name == "network.har" && (!json.Valid(b) || !bytes.Contains(b, []byte("[secret:typed]"))) {
			t.Error("the network log is not valid JSON with the echoed value hidden")
		}
	}

	st := r.svc.Recordings()
	pg, err := st.Read(res.Session, record.Query{})
	if err != nil {
		t.Fatal(err)
	}
	var fills, echoed int
	for _, e := range pg.Entries {
		if e.Tool == "fill" && strings.Contains(string(e.Args), "[secret:typed]") {
			fills++
		}
		if strings.Contains(e.URLAfter, "[secret:typed]") {
			echoed++
		}
		if e.Tool == "fill" && e.Seq < 4 && strings.Contains(string(e.Args), "#user") && !strings.Contains(string(e.Args), "ana") {
			t.Errorf("an ordinary field was hidden: %s", e.Args)
		}
	}
	if fills != 3 || echoed == 0 {
		t.Errorf("%d fills with a hidden password, %d echoes in an address:\n%+v", fills, echoed, pg.Entries)
	}

	_, _, _, err = r.svc.SaveReplay(res.Session, replay.SaveOptions{Name: "login"}, r.svc.Replays(), false)
	if err == nil || !strings.Contains(err.Error(), "hidden by the masker") {
		t.Errorf("a script was made of a typed password: %v", err)
	}

	r.must("session", `{"action":"close"}`)
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if m, ok := st.Find(res.Session); ok && m.Ended != nil {
			break
		}
	}
	_ = filepath.WalkDir(st.Root(), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Error(err)
			return nil
		}
		leak(p, b)
		return nil
	})
}
