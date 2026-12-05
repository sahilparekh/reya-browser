package tabs

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A dialog or download that comes while a person has the session under a private pause is
// tagged then: the dialog list keeps only what is needed to free the page, and the download
// stays out of the agent's lists and claims.
func TestPrivateDialogsAndDownloads(t *testing.T) {
	var private atomic.Bool
	dir := filepath.Join(t.TempDir(), "downloads")
	env := startFake(t, func(o *Options) {
		o.DownloadDir = dir
		o.Private = private.Load
		o.Dialogs.AskTimeout = 5 * time.Second
	})
	real, _ := filepath.EvalSymlinks(dir)
	top := env.firstTarget()
	download := func(guid, name string) {
		t.Helper()
		_ = env.fake.Emit("", "Browser.downloadWillBegin", map[string]any{"frameId": top, "guid": guid, "url": "https://app.test/f", "suggestedFilename": name})
		if err := os.WriteFile(filepath.Join(real, guid), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = env.fake.Emit("", "Browser.downloadProgress", map[string]any{"guid": guid, "totalBytes": 1, "receivedBytes": 1, "state": "completed"})
	}
	download("11111111-1111-1111-1111-111111111111", "public.csv")
	env.waitFor("the public download", func() bool { return len(env.tr.Downloads()) == 1 })
	private.Store(true)
	download("22222222-2222-2222-2222-222222222222", "statement.pdf")
	env.emitOn(top, "Page.javascriptDialogOpening", map[string]any{"url": "https://app.test/", "frameId": top,
		"message": "Transfer 4711 to account?", "type": "confirm", "hasBrowserHandler": true, "defaultPrompt": ""})
	env.waitNotice(EventDialogOpened, nil)
	// The tag is set when the start is handled, so wait for that before the pause ends.
	env.waitFor("the private download's start", func() bool {
		env.tr.mu.Lock()
		defer env.tr.mu.Unlock()
		return len(env.tr.dl.recs) == 2
	})
	private.Store(false)
	time.Sleep(200 * time.Millisecond) // the private download's completion is handled
	for _, d := range env.tr.Downloads() {
		if strings.Contains(d.Path, "statement") {
			t.Errorf("the private download is listed: %+v", d)
		}
	}
	res, err := env.tr.HandleDialog(ctxT(t, 5*time.Second), DialogRequest{Action: DialogList})
	if err != nil || len(res.Pending) != 1 {
		t.Fatalf("dialog list %+v %v", res, err)
	}
	if d := res.Pending[0]; strings.Contains(d.Message, "4711") || !d.Private {
		t.Errorf("the private dialog shows %+v", d)
	}
}
