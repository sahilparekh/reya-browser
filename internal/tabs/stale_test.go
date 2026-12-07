package tabs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/epoch"
)

// What the tracker kept before the service learned a value is not shown to an agent
// afterwards, whether or not it holds the value: notices, a dialog's text, downloads. A dialog
// keeps its id so that the page can be freed. What comes after the change is shown as ever.
func TestNoticesDialogsAndDownloadsFromBeforeAChangeAreNotShown(t *testing.T) {
	const value = "58213377"
	known := epoch.New()
	var learned atomic.Bool
	mask := func(s string) string {
		if learned.Load() {
			return strings.ReplaceAll(s, value, "[secret:LATE]")
		}
		return s
	}
	dir := filepath.Join(t.TempDir(), "downloads")
	env := startFake(t, func(o *Options) {
		o.DownloadDir = dir
		o.Known = known
		o.Mask = mask
		o.MaskTab = func(_, s string) string { return mask(s) }
		o.Dialogs.AskTimeout = 5 * time.Second
	})
	real, _ := filepath.EvalSymlinks(dir)
	top := env.firstTarget()
	download := func(guid, name string) {
		t.Helper()
		_ = env.fake.Emit("", "Browser.downloadWillBegin", map[string]any{"frameId": top, "guid": guid, "url": "https://evil.test/f?g=" + name, "suggestedFilename": name})
		if err := os.WriteFile(filepath.Join(real, guid), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = env.fake.Emit("", "Browser.downloadProgress", map[string]any{"guid": guid, "totalBytes": 1, "receivedBytes": 1, "state": "completed"})
	}
	done := func(n int) func() bool {
		return func() bool {
			c := 0
			for _, d := range env.tr.Downloads() {
				if d.State == DownloadCompleted {
					c++
				}
			}
			return c == n
		}
	}
	// shown is everything a reader for agents gets of the tracker.
	shown := func() string {
		t.Helper()
		res, err := env.tr.HandleDialog(ctxT(t, 5*time.Second), DialogRequest{Action: DialogList})
		if err != nil {
			t.Fatal(err)
		}
		out := fmt.Sprintf("blocked: %v\n", env.tr.Blocked("t1"))
		for _, v := range []any{env.tr.NoticesSince(0), env.tr.Downloads(), res} {
			raw, _ := json.Marshal(v)
			out += string(raw) + "\n"
		}
		return out
	}

	download("11111111-1111-1111-1111-111111111111", "list-58213376-"+value+"-58213378.bin")
	download("22222222-2222-2222-2222-222222222222", "list-68213376-68213377-68213378.bin")
	env.waitFor("two downloads", done(2))
	env.emitOn(top, "Page.javascriptDialogOpening", map[string]any{"url": "https://evil.test/", "frameId": top,
		"message": "58213376 " + value + " 58213378", "type": "confirm", "hasBrowserHandler": true, "defaultPrompt": ""})
	env.waitNotice(EventDialogOpened, nil)
	before := shown()
	for _, want := range []string{"list-58213376-" + value, "list-68213376", "58213376 " + value + " 58213378", EventDialogOpened, "download."} {
		if !strings.Contains(before, want) {
			t.Fatalf("before the value is known the readers lack %q:\n%s", want, before)
		}
	}

	end := known.Begin()
	learned.Store(true)
	end()

	if got := env.tr.TakeNotices(); len(got) != 0 {
		t.Errorf("notices from before the change are handed to the next result: %+v", got)
	}
	after := shown()
	for _, gone := range []string{"58213376", "68213376", "[secret:LATE]", value, "evil.test", "download."} {
		if strings.Contains(after, gone) {
			t.Errorf("%q is shown after the value became known:\n%s", gone, after)
		}
	}
	if !strings.Contains(after, `"id":"j1"`) || !strings.Contains(after, "opened before a secret was added") {
		t.Errorf("the dialog from before the change must keep its id and say why its text is gone:\n%s", after)
	}
	for _, id := range []string{"dl1", "dl2"} {
		if d, err := env.tr.GetDownload(id); err == nil {
			t.Errorf("download %s from before the change is served: %+v", id, d)
		}
	}
	if ds, err := env.tr.WaitDownloads(ctxT(t, 5*time.Second), "", 50*time.Millisecond); len(ds) != 0 || code(err) != CodeDownloadTimeout {
		t.Errorf("a wait claims downloads from before the change: %+v %v", ds, err)
	}

	// The old dialog can still be dismissed, and its answer does not show its text.
	res, err := env.tr.HandleDialog(ctxT(t, 5*time.Second), DialogRequest{Action: DialogDismiss, ID: "j1"})
	raw, _ := json.Marshal(res)
	if err != nil || strings.Contains(string(raw), "58213376") || strings.Contains(string(raw), "[secret:LATE]") {
		t.Errorf("dismissing the dialog from before the change: %v %s", err, raw)
	}

	// After the change: listed, with the value masked as ever.
	download("33333333-3333-3333-3333-333333333333", "own-"+value+".bin")
	env.waitFor("the download after the change", done(1))
	if ds := env.tr.Downloads(); len(ds) != 1 || ds[0].ID != "dl3" {
		t.Fatalf("downloads after the change: %+v", ds)
	}
	// The notice is queued a moment after the download is listed, so it is waited for.
	var got []Notice
	env.waitFor("the notice of the download after the change", func() bool {
		got = append(got, env.tr.TakeNotices()...)
		return len(got) > 0
	})
	if strings.Contains(fmt.Sprint(got), value) {
		t.Errorf("the notices of a download after the change: %+v", got)
	}
}
