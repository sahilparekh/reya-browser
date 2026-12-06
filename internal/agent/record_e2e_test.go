package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// recVaultValue is typed from the vault; it has characters that URL and base64 encodings change.
const recVaultValue = "Vq7+Rec/rd=Vault&Secret-9931"

// recSpellings are the forms of a secret the recording must never hold: the value, its encodings,
// its case variants and its starts and ends of six characters or more.
func recSpellings(v string) []string {
	out := []string{v, url.QueryEscape(v), url.PathEscape(v), strings.ToLower(v), strings.ToUpper(v),
		base64.StdEncoding.EncodeToString([]byte(v)), base64.URLEncoding.EncodeToString([]byte(v)),
		base64.RawStdEncoding.EncodeToString([]byte(v)), base64.RawURLEncoding.EncodeToString([]byte(v)),
		hex.EncodeToString([]byte(v)), strings.ToUpper(hex.EncodeToString([]byte(v)))}
	if b, err := json.Marshal(v); err == nil {
		out = append(out, strings.Trim(string(b), `"`))
	}
	for n := 6; n < len(v); n++ {
		out = append(out, v[:n], v[len(v)-n:])
	}
	return out
}

func recLeak(t *testing.T, where string, data []byte) {
	t.Helper()
	for _, s := range recSpellings(recVaultValue) {
		if bytes.Contains(data, []byte(s)) {
			t.Errorf("%s holds the secret as %q", where, s)
			return
		}
	}
	if bytes.Contains(data, []byte(reviewPass[:8])) {
		t.Errorf("%s holds the host secret", where)
	}
}

func recVault(t *testing.T) *vault.Vault {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 7)
	}
	v, err := vault.Open(filepath.Join(t.TempDir(), "vault"), vault.Options{
		Sources: []vault.KeySource{vault.NewStaticKeySource("test", key)}, Create: true, Scratch: true,
		Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.Close() })
	domains := []string{"app.test"}
	if _, err := v.Put(vault.PutRequest{Name: "VPASS", Value: []byte(recVaultValue), Scope: vault.ScopeUpdate{Domains: &domains}, Actor: vault.ActorCLI}); err != nil {
		t.Fatal(err)
	}
	return v
}

// The action log of a real session: every command is logged with its target and screenshots,
// typed secrets are logged by name, and neither the files on disk, the agent's log, nor an
// exported trace hold a secret in any spelling, even from a page that echoes the typed value
// into its title, address, text, console and requests.
func TestRecordingRealBrowser(t *testing.T) {
	v := recVault(t)
	r := startRigWith(t, func(o *runtime.Options) {
		o.Vault, o.NoVault = v, false
		o.Config.Secrets.Source = runtime.SourceVaultHost
		o.Config.Record.Thumbs = "both"
		o.Config.Record.KeepNetwork = "bodies"
	})
	r.must("open", `{"url":"https://app.test/agent-review/echo"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>VPASS</secret>"}`)
	afterTyping()
	r.must("click", `{"target":"#echo"}`)
	r.must("batch", `{"steps":[{"tool":"fill","args":{"target":"#user","value":"ana"}},{"tool":"act","args":{"action":"type","target":"#c","text":"x<secret>VPASS</secret>"}},{"tool":"click","args":{"target":"#echo"}}]}`)
	r.must("snapshot", `{}`)
	logText := r.must("record", `{"last":20}`)
	for _, want := range []string{"open", "fill", `click @e4 button "Echo"`, "batch", "step 1 fill", "step 3 click", "snapshot"} {
		if !strings.Contains(logText, want) {
			t.Errorf("record log lacks %q:\n%s", want, logText)
		}
	}
	_, res := r.call("record", `{"action":"export"}`)
	if res.IsError() || len(res.Artifacts) != 1 {
		t.Fatalf("export: %+v", res)
	}
	trace := res.Artifacts[0].Path

	st := r.svc.Recordings()
	if st == nil {
		t.Fatal("no store")
	}
	pg, err := st.Read(res.Session, record.Query{})
	if err != nil {
		t.Fatal(err)
	}
	byTool := map[string][]record.Entry{}
	for _, e := range pg.Entries {
		byTool[e.Tool] = append(byTool[e.Tool], e)
	}
	fill := byTool["fill"]
	if len(fill) < 2 || !strings.Contains(string(fill[0].Args), "<secret>VPASS</secret>") {
		t.Fatalf("fill entries %+v", fill)
	}
	clicks := byTool["click"]
	if len(clicks) < 2 {
		t.Fatalf("click entries %+v", clicks)
	}
	c := clicks[0]
	if len(c.Targets) != 1 || c.Targets[0].Locators == nil || !strings.Contains(string(c.Targets[0].Locators), `"css":"#echo"`) {
		t.Errorf("click target %+v", c.Targets)
	}
	if c.Thumbs == nil || c.Thumbs.Before == "" || c.Thumbs.After == "" {
		t.Errorf("click screenshots %+v notes %v", c.Thumbs, c.Notes)
	}
	if c.URLBefore == "" || c.URLAfter == "" || c.Tab == "" || c.Source != "other" && c.Source == "" {
		t.Errorf("click entry %+v", c)
	}
	var steps int
	for _, e := range pg.Entries {
		if e.Parent != "" && e.Step != nil {
			steps++
		}
	}
	if steps != 3 {
		t.Errorf("batch steps logged: %d", steps)
	}
	t.Logf("click: %d ms; entries %d", c.MS, len(pg.Entries))

	// The exported trace, each file decompressed.
	zr, err := zip.OpenReader(trace)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		recLeak(t, "trace "+f.Name, b)
		// The page sent the typed value out (base64 in a query): the request is there, masked.
		if f.Name == "network.har" && (!bytes.Contains(b, []byte("agent-review/form?q=")) || !bytes.Contains(b, []byte("[secret:VPASS"))) {
			t.Errorf("the trace's network log lacks the echoed request, masked")
		}
	}
	_ = zr.Close()
	for _, want := range []string{"actions.jsonl", "network.har", "events.jsonl", "manifest.json", c.Thumbs.After} {
		if !names[want] {
			t.Errorf("trace lacks %s: %v", want, names)
		}
	}

	// Under a private pause nothing of the page is logged: no address, title, target or picture.
	op := session.Caller{Owner: "dashboard", Human: true}
	pctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, _, err := r.svc.Manager().Pause(pctx, op, res.Session, session.PauseRequest{By: session.PauseByOperator,
		Kind: session.PauseManual, Reason: "signing in", Private: true}); err != nil {
		t.Fatal(err)
	}
	r.call("click", `{"target":"#echo"}`)
	r.call("snapshot", `{}`)
	if _, err := r.svc.Manager().Resume(pctx, op, res.Session); err != nil {
		t.Fatal(err)
	}
	if pg, _ := st.Read(res.Session, record.Query{Last: 2}); len(pg.Entries) != 2 {
		t.Errorf("entries under the pause: %+v", pg.Entries)
	} else {
		for _, e := range pg.Entries {
			if !e.Private || e.URLBefore != "" || e.URLAfter != "" || e.TitleAfter != "" || e.Thumbs != nil || len(e.Targets) != 0 {
				t.Errorf("an entry under a private pause holds page details: %+v", e)
			}
		}
	}

	// The session ends: its network log is saved beside the recording.
	r.must("session", `{"action":"close"}`)
	m, ok := st.Find(res.Session)
	if !ok {
		t.Fatal("recording gone")
	}
	deadline := time.Now().Add(20 * time.Second)
	for m.Ended == nil && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		m, _ = st.Find(res.Session)
	}
	if m.Ended == nil || !m.Network {
		t.Errorf("recording after the session ended: %+v", m)
	}
	if pg, _ := st.Read(res.Session, record.Query{Last: 1}); len(pg.Entries) != 1 || pg.Entries[0].Tool != "session" {
		t.Errorf("the close is not the last entry of the session's log: %+v", pg.Entries)
	}
	files := 0
	_ = filepath.WalkDir(st.Root(), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Error(err)
			return nil
		}
		files++
		if m := permtest.LPerm(t, p); m != 0o600 {
			t.Errorf("%s has mode %v", p, m)
		}
		recLeak(t, p, b)
		return nil
	})
	if files < 5 {
		t.Errorf("only %d files in the recording", files)
	}
	r.outMu.Lock()
	out := r.out.String()
	r.outMu.Unlock()
	recLeak(t, "agent output", []byte(out))
}
