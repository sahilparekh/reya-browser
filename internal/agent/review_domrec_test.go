package agent

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/runtime"
)

// reviewSplitPage shows what is typed into its field in groups of six characters, each group an
// element of its own, the way card and key previews show a value. It counts its renders.
const reviewSplitPage = `<!doctype html><meta charset="utf-8"><title>Key preview</title>
<label>Key <input id="key" aria-label="Key"></label>
<p id="show"></p><p id="n">renders 0</p>
<script>
var n = 0;
document.getElementById('key').addEventListener('input', function (e) {
  var v = e.target.value, show = document.getElementById('show');
  show.replaceChildren();
  for (var i = 0; i < v.length; i += 6) {
    var s = document.createElement('span');
    s.textContent = v.slice(i, i + 6);
    show.appendChild(s);
    show.appendChild(document.createTextNode(' '));
  }
  document.getElementById('n').textContent = 'renders ' + (++n);
});
</script>`

// reviewMiddles are the six-character groups of the vault value that neither start nor end it.
func reviewMiddles(v string) []string {
	var out []string
	for i := 6; i+6 < len(v); i += 6 {
		out = append(out, v[i:i+6])
	}
	return out
}

// The DOM recording masks every string of a batch on its own (and the whole line as bytes), so a
// secret the page shows split by markup is never seen whole: the vault masker matches whole
// values and the typed-secret fragments only starts and ends, so every middle piece is written to
// dom/*.jsonl.gz and served to the dashboard and the export in the clear; the pieces together
// give the value back. Screenshots of the same page paint such text over (textMatches compares
// each element's joined text), so the DOM recording is the one output that keeps it.
func TestReviewDOMRecordingKeepsSecretSplitByMarkup(t *testing.T) {
	v := recVault(t)
	r := startRigWith(t, func(o *runtime.Options) {
		o.Vault, o.NoVault = v, false
		o.Config.Secrets.Source = runtime.SourceVaultHost
		o.Config.Record.Visual = "dom"
	})
	r.svcSite.HandleFunc("app.test", "GET /review-domrec/split", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, reviewSplitPage)
	})
	r.must("open", `{"url":"https://app.test/review-domrec/split"}`)
	r.must("fill", `{"target":"#key","value":"<secret>VPASS</secret>"}`)
	_, res := r.call("snapshot", `{}`)
	id := res.Session
	st := r.svc.Recordings()
	// The last group of the value, masked as an end of it, shows the whole value was rendered.
	want := "VPASS]"
	var all []byte
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if pg, err := st.ReadDOM(id, record.DOMQuery{MaxBytes: 1 << 30}); err == nil {
			all = bytes.Join(func() [][]byte {
				out := make([][]byte, len(pg.Batches))
				for i, b := range pg.Batches {
					out[i] = b
				}
				return out
			}(), []byte("\n"))
			if bytes.Contains(all, []byte(want)) {
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !bytes.Contains(all, []byte(want)) {
		i := bytes.LastIndex(all, []byte("renders"))
		t.Fatalf("the DOM recording never showed the last render (%d bytes; last %q)", len(all), all[max(0, i-200):min(len(all), i+40)])
	}
	var leaked []string
	for _, m := range reviewMiddles(recVaultValue) {
		if bytes.Contains(all, []byte(m)) || bytes.Contains(all, []byte(strings.ReplaceAll(m, "&", `&`))) {
			leaked = append(leaked, m)
		}
	}
	// And on disk, in the chunk files.
	var disk []string
	_ = filepath.WalkDir(st.Root(), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".jsonl.gz") {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return nil
		}
		defer f.Close()
		zr, err := gzip.NewReader(f)
		if err != nil {
			return nil
		}
		b, _ := io.ReadAll(zr)
		for _, m := range reviewMiddles(recVaultValue) {
			if bytes.Contains(b, []byte(m)) {
				disk = append(disk, filepath.Base(p)+": "+m)
			}
		}
		return nil
	})
	if len(leaked) > 0 || len(disk) > 0 {
		t.Errorf("pieces of the vault secret are in the DOM recording in the clear: read %q, on disk %q (the value is %d characters; these are all its middle groups)",
			leaked, disk, len(recVaultValue))
	}
}
