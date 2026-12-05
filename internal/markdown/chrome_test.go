package markdown_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/markdown"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

const serializePage = `<!DOCTYPE html>
<html><head><title>Serializer page</title>
<style>.gone { display: none } .cv { content-visibility: hidden }</style></head>
<body>
<h1>Serializer page</h1>
<p>VISIBLE-TEXT with a <a href="/rel/path">relative link</a> and <img src="/i.png" alt="An image">.</p>
<div class="gone">CSS-HIDDEN</div>
<div class="cv">CV-HIDDEN</div>
<p hidden="until-found">UNTIL-FOUND</p>
<div style="visibility:hidden">VIS-HIDDEN <span style="visibility:visible">VIS-CHILD</span></div>
<my-card><p>SLOTTED-LIGHT</p></my-card>
<iframe src="/mdser/frame.html" width="300" height="100"></iframe>
<iframe src="https://idp.test/mdser/cross.html" width="300" height="100"></iframe>
<form>
  <label for="pw">Password</label><input type="password" id="pw" name="pw">
  <label for="t">Name</label><input type="text" id="t" value="ATTR-VALUE">
  <textarea aria-label="Notes">TA-CONTENT</textarea>
  <input type="submit" value="Send it">
</form>
<script>
  customElements.define('my-card', class extends HTMLElement {
    constructor() {
      super();
      this.attachShadow({mode: 'open'}).innerHTML = '<h2>SHADOW-HEADING</h2><slot></slot><p>SHADOW-TAIL</p>';
    }
  });
  document.getElementById('pw').value = 'TYPED-SECRET';
  document.getElementById('t').value = 'TYPED-NAME';
</script>
</body></html>`

// TestSerializeScriptInChrome runs the serializer in a real browser's
// isolated world and converts what it returns.
func TestSerializeScriptInChrome(t *testing.T) {
	chrometest.Require(t)
	browserslot.Acquire(t)
	site := testsite.Start(t)
	serve := func(host, path, body string) {
		site.HandleFunc(host, path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(body))
		})
	}
	serve("app.test", "/mdser/page.html", serializePage)
	serve("app.test", "/mdser/frame.html", `<!DOCTYPE html><body><p>FRAME-TEXT <a href="inner.html">inner link</a></p></body>`)
	serve("idp.test", "/mdser/cross.html", `<!DOCTYPE html><body><p>CROSS-FRAME</p></body>`)
	serve("app.test", "/mdser/deep.html", `<!DOCTYPE html><title>Deep</title><body><p>TOP-TEXT</p>`+
		strings.Repeat("<div>", 450)+`<p>DEEP-SHOWN</p><script>var x = "DEEP-SCRIPT";</script><style>.d{} /* DEEP-STYLE */</style>`+
		`<div style="display:none">DEEP-NONE</div><div hidden>DEEP-HIDDEN</div><span style="visibility:hidden">DEEP-VIS</span>`+
		`<textarea>DEEP-TA</textarea><select><option>DEEP-OPT</option></select><input id="deepin" value="DEEP-ATTR">`+
		`<template>DEEP-TEMPLATE</template><noscript>DEEP-NOSCRIPT</noscript>`+
		strings.Repeat("</div>", 450)+`<script>document.getElementById('deepin').value = 'DEEP-TYPED';</script></body>`)

	b := chrometest.Launch(t, chrometest.Options(t, site))
	reg, err := worlds.New(b.Conn(), worlds.RandomName(), worlds.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reg.Close)
	m := targets.New(b.Conn(), targets.Options{OnAttach: func(tg *targets.Target) {
		if tg.Type() == "page" || tg.Type() == "iframe" {
			reg.Track(tg.Session())
		}
	}})
	t.Cleanup(m.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	tg, err := m.Open(ctx, "", targets.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s := tg.Session()
	loaded := s.Listen(page.LoadEventFired.Method)
	defer loaded.Close()
	const pageURL = "https://app.test/mdser/page.html"
	if res, err := cdproto.Call(ctx, s, page.Navigate, page.NavigateParams{URL: pageURL}); err != nil || res.ErrorText != "" {
		t.Fatalf("navigate: %v %v", err, res)
	}
	select {
	case <-loaded.C():
	case <-ctx.Done():
		t.Fatal("page did not load")
	}

	var src string
	if err := reg.CallValue(ctx, s, "", markdown.SerializeScript, []any{nil, 0}, &src); err != nil {
		t.Fatalf("serialize: %v", err)
	}
	for _, bad := range []string{"TYPED-SECRET", "TYPED-NAME", "ATTR-VALUE", "TA-CONTENT", "<script", "customElements"} {
		if strings.Contains(src, bad) {
			t.Errorf("serialized HTML contains %q:\n%s", bad, src)
		}
	}
	r, err := markdown.Convert(src, markdown.Options{BaseURL: pageURL, IncludeTitle: true})
	if err != nil {
		t.Fatal(err)
	}
	out := r.Markdown
	for _, want := range []string{
		"# Serializer page", "VISIBLE-TEXT", "[relative link](https://app.test/rel/path)", "![An image]",
		"VIS-CHILD", "## SHADOW-HEADING", "SLOTTED-LIGHT", "SHADOW-TAIL", "FRAME-TEXT",
		"[inner link](https://app.test/mdser/inner.html)", "Password (password)", "Name (text)", "submit “Send it”",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("markdown lacks %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{"CSS-HIDDEN", "CV-HIDDEN", "UNTIL-FOUND", "VIS-HIDDEN", "CROSS-FRAME", "TYPED-", "ATTR-VALUE", "TA-CONTENT"} {
		if strings.Contains(out, bad) {
			t.Errorf("markdown contains %q:\n%s", bad, out)
		}
	}
	if strings.Index(out, "SHADOW-HEADING") > strings.Index(out, "SLOTTED-LIGHT") || strings.Index(out, "SLOTTED-LIGHT") > strings.Index(out, "SHADOW-TAIL") {
		t.Errorf("slotted content out of order:\n%s", out)
	}

	// One element, and the size cap.
	var part string
	if err := reg.CallValue(ctx, s, "", `function(){ return (`+markdown.SerializeScript+`)(document.querySelector('form'), 0); }`, nil, &part); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(part, "<form") || strings.Contains(part, "VISIBLE-TEXT") {
		t.Errorf("element serialization:\n%s", part)
	}
	var capped string
	if err := reg.CallValue(ctx, s, "", markdown.SerializeScript, []any{nil, 300}, &capped); err != nil {
		t.Fatal(err)
	}
	if len([]rune(capped)) > 300 {
		t.Errorf("cap ignored: %d characters", len([]rune(capped)))
	}

	// Deeper than the serializer's element limit: only shown text.
	loaded2 := s.Listen(page.LoadEventFired.Method)
	defer loaded2.Close()
	if res, err := cdproto.Call(ctx, s, page.Navigate, page.NavigateParams{URL: "https://app.test/mdser/deep.html"}); err != nil || res.ErrorText != "" {
		t.Fatalf("navigate: %v %v", err, res)
	}
	select {
	case <-loaded2.C():
	case <-ctx.Done():
		t.Fatal("deep page did not load")
	}
	var deep string
	if err := reg.CallValue(ctx, s, "", markdown.SerializeScript, []any{nil, 0}, &deep); err != nil {
		t.Fatalf("serialize deep page: %v", err)
	}
	dr, err := markdown.Convert(deep, markdown.Options{BaseURL: "https://app.test/mdser/deep.html"})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{deep, dr.Markdown} {
		if !strings.Contains(s, "TOP-TEXT") || !strings.Contains(s, "DEEP-SHOWN") {
			t.Errorf("deep page lost shown text:\n%.2000s", s)
		}
		for _, bad := range []string{"DEEP-SCRIPT", "DEEP-STYLE", "DEEP-NONE", "DEEP-HIDDEN", "DEEP-VIS", "DEEP-TA",
			"DEEP-OPT", "DEEP-ATTR", "DEEP-TYPED", "DEEP-TEMPLATE", "DEEP-NOSCRIPT"} {
			if strings.Contains(s, bad) {
				t.Errorf("deep page output contains %q", bad)
			}
		}
	}
}
