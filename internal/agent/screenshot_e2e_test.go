package agent

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"strings"
	"testing"
)

// Distinctive colours of the screenshot page, each used by one thing that must not show.
var (
	pwGreen   = [3]int{0x00, 0xff, 0x00} // the password field's background
	typedPink = [3]int{0xff, 0x00, 0xff} // a text field that receives the secret
	textBlue  = [3]int{0x00, 0x96, 0xff} // the colour of text: the secret, and a harmless line
)

func shotPages(r *rig) {
	split := reviewPass[:7] + "<b>" + reviewPass[7:15] + "</b>" + reviewPass[15:]
	r.svcSite.HandleFunc("app.test", "GET /shot/form", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Shot</title>
<style>body{margin:20px;font:28px sans-serif;background:#fff}
input{display:block;margin:10px 0;width:420px;height:44px;font-size:24px;border:0}
#pw{background:#00ff00;color:#00ff00}#c{background:#ff00ff;color:#ff00ff}
p{color:#0096ff;margin:10px 0}</style>
<input id="pw" type="password" aria-label="Password">
<input id="c" aria-label="Note">
<p id="secret">`+split+`</p>
<p id="plain">Plain harmless words</p>`)
	})
}

// countNear counts the pixels of img within d of colour c in every channel.
func countNear(img image.Image, c [3]int, d int) int {
	n := 0
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			if abs(int(r>>8)-c[0]) <= d && abs(int(g>>8)-c[1]) <= d && abs(int(bl>>8)-c[2]) <= d {
				n++
			}
		}
	}
	return n
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// pixelsOf takes a PNG screenshot of the active tab and decodes it.
func (r *rig) pixelsOf(args string) (image.Image, string) {
	r.t.Helper()
	text, res := r.call("screenshot", args)
	if res.IsError() {
		r.t.Fatalf("screenshot %s:\n%s", args, text)
	}
	if res.Image == nil || res.Image.MIME != "image/png" || len(res.Image.Data) == 0 {
		r.t.Fatalf("screenshot %s returned no PNG image block: %+v", args, res.Image)
	}
	img, err := png.Decode(bytes.NewReader(res.Image.Data))
	if err != nil {
		r.t.Fatal(err)
	}
	return img, text
}

// A screenshot paints over the password field, a text field that received the secret and text
// that shows a known secret even when markup splits it; the rest of the page is untouched.
func TestScreenshotMasksSecrets(t *testing.T) {
	r := startRig(t)
	shotPages(r)
	r.must("open", `{"url":"https://app.test/shot/form"}`)

	before, _ := r.pixelsOf(`{"format":"png"}`)
	if countNear(before, typedPink, 8) == 0 || countNear(before, textBlue, 24) == 0 {
		t.Fatal("the page's colours do not show before anything was typed; the test proves nothing")
	}
	if n := countNear(before, pwGreen, 8); n != 0 {
		t.Errorf("%d pixels of the password field show before it was filled", n)
	}

	r.must("fill", `{"fields":{"#pw":"<secret>APP_PASS</secret>","#c":"<secret>APP_PASS</secret>"}}`)
	after, text := r.pixelsOf(`{"format":"png"}`)
	if n := countNear(after, pwGreen, 8); n != 0 {
		t.Errorf("%d pixels of the filled password field show", n)
	}
	if n := countNear(after, typedPink, 8); n != 0 {
		t.Errorf("%d pixels of the text field that received the secret show", n)
	}
	// The harmless line keeps its colour; the secret line has none left.
	plain := countNear(after, textBlue, 24)
	if plain == 0 {
		t.Error("the harmless text was painted over too")
	}
	if !strings.Contains(text, "screenshot.masked") || !strings.Contains(text, `"masked":[[`) {
		t.Errorf("the result does not list the masked areas:\n%s", text)
	}

	// The secret line alone: nothing of its colour may show.
	el, eltext := r.pixelsOf(`{"target":"#secret","format":"png"}`)
	if n := countNear(el, textBlue, 24); n != 0 {
		t.Errorf("%d pixels of the secret text show in an element capture:\n%s", n, eltext)
	}

	// Full page and JPEG work too, and the image block says what it is.
	_, res := r.call("screenshot", `{"full_page":true}`)
	if res.IsError() || res.Image == nil || res.Image.MIME != "image/jpeg" {
		t.Errorf("full-page capture: %+v", res.Error)
	}
	if _, res := r.call("screenshot", `{"target":"#nothing-here"}`); !res.IsError() {
		t.Error("an element capture of a missing element succeeded")
	}
}
