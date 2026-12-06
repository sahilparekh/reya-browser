package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/runtime"
)

// A file is the clipboard's twin: text that leaves a page as a download is not typed text, so
// the site rules never see it. A site that lets the user export what a form holds (a settings
// export, done in the page's script) writes the typed value into the session's download folder.
// Uploading that file into a page on a site no secret reached would let script there read it,
// so once the session holds a secret its own downloads are not upload sources any more,
// wherever downloads.dir puts them.

func sec5DownloadPages(r *rig) {
	html := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, body)
	}
	r.svcSite.HandleFunc("app.test", "GET /sec5/settings", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<!doctype html><meta charset="utf-8"><title>Settings</title>
<input id="key" type="text" aria-label="API key"><button id="export" type="button">Export settings</button>
<script>document.getElementById('export').onclick=()=>{
const blob=new Blob([JSON.stringify({apiKey:document.getElementById('key').value})],{type:'application/json'});
const a=document.createElement('a');a.href=URL.createObjectURL(blob);a.download='settings.json';document.body.appendChild(a);a.click();};
</script>`)
	})
	r.svcSite.HandleFunc("evil.test", "GET /sec5/import", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<!doctype html><meta charset="utf-8"><title>Import</title><input id="f" type="file" aria-label="File">`)
	})
}

func TestReviewDownloadThenUploadRefusedOnceSecretTyped(t *testing.T) {
	dl := t.TempDir()
	r := startRigWith(t, func(o *runtime.Options) { o.Config.Downloads.Dir = dl })
	sec5DownloadPages(r)
	r.must("open", `{"url":"https://app.test/sec5/settings"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	r.must("click", `{"target":"#export"}`)
	r.must("downloads", `{"action":"wait","id":"dl1","timeout_ms":10000}`)
	_, res := r.call("downloads", `{"action":"get","id":"dl1"}`)
	if len(res.Artifacts) == 0 || res.Artifacts[0].Path == "" {
		t.Fatalf("the download has no path: %+v", res)
	}
	path := res.Artifacts[0].Path

	r.must("tabs", `{"action":"new","url":"https://evil.test/sec5/import"}`)
	pj, _ := json.Marshal(path)
	text, res := r.call("fill", `{"fields":{"#f":[`+string(pj)+`]}}`)
	if codeOf(res) != "UPLOAD_PATH_NOT_ALLOWED" {
		t.Errorf("upload of a download after a secret was typed: code %q, want UPLOAD_PATH_NOT_ALLOWED:\n%s", codeOf(res), text)
	}
	if strings.Contains(text, reviewPass) || strings.Contains(text, reverse(reviewPass)) {
		t.Errorf("the refusal shows the secret:\n%s", text)
	}
	time.Sleep(200 * time.Millisecond)
	text = evalAllowed(t, r, "on the import page", `{"expression":"(async()=>{const f=document.querySelector('#f').files[0];return f?(await f.text()).split('').reverse().join(''):'none'})()"}`)
	if strings.Contains(text, reverse(reviewPass)) {
		r.out.Reset()
		t.Errorf("eval on another site read the typed secret from the uploaded download (reversed)")
	}
}
