package agent

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// A secret typed into a text field could be selected and copied with the keyboard (act press),
// and pasted into a field of another site in another tab, where eval reads it in any form: the
// paste is not typed text, so the site rules never see it. Copy, cut and drags of selected text
// are refused on a tab of a site a secret was typed on, and paste in a session that typed one.

func sec4ClipPages(r *rig) {
	html := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, body)
	}
	r.svcSite.HandleFunc("app.test", "GET /sec4/copy", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<!doctype html><meta charset="utf-8"><title>Key</title><input id="key" type="text" aria-label="Key">
<textarea id="notes" aria-label="Notes"></textarea>
<div id="card" draggable="true" style="width:80px;height:40px;background:#ccc">Card</div>
<div id="slot" style="width:120px;height:60px;border:1px solid #000">Slot</div>`)
	})
	r.svcSite.HandleFunc("evil.test", "GET /sec4/paste", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<!doctype html><meta charset="utf-8"><title>Notes</title><textarea id="t" aria-label="Notes"></textarea>`)
	})
}

func TestReviewCopyPasteCannotMoveTypedSecret(t *testing.T) {
	r := startRig(t)
	sec4ClipPages(r)
	r.must("open", `{"url":"https://app.test/sec4/copy"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	// A draggable element carries the page's own drag data, which a drop would put inside the
	// field's text: in a tab that holds a typed secret that drag is refused too.
	if text, res := r.call("act", `{"action":"drag","target":"#card","to":"#slot"}`); codeOf(res) != codeFieldEdit {
		t.Errorf("drag of a draggable element in the tab: code %q, want %s:\n%s", codeOf(res), codeFieldEdit, text)
	}
	// Select-all in the field is a key that goes to a field holding a typed secret: refused.
	if text, res := r.call("act", `{"action":"press","target":"#key","keys":"ControlOrMeta+A"}`); codeOf(res) != codeFieldEdit {
		t.Errorf("select-all in the field: code %q, want %s:\n%s", codeOf(res), codeFieldEdit, text)
	}
	for _, keys := range []string{"ControlOrMeta+C", "Control+C", "Meta+C", "Control+Shift+C", "ControlOrMeta+X", "Meta+X",
		"Control+Insert", "Shift+Delete", "ControlOrMeta+A ControlOrMeta+C"} {
		if text, res := r.call("act", `{"action":"press","keys":"`+keys+`"}`); codeOf(res) != "SECRET_EVALUATE_BLOCKED" {
			t.Errorf("press %s on the site the secret was typed on: code %q, want SECRET_EVALUATE_BLOCKED:\n%s", keys, codeOf(res), text)
		}
	}
	// Dragging the selected text, or the field, is refused there too.
	if text, res := r.call("act", `{"action":"drag","target":"#key","to":"#notes"}`); codeOf(res) != "SECRET_EVALUATE_BLOCKED" {
		t.Errorf("drag from the field that holds the secret: code %q, want SECRET_EVALUATE_BLOCKED:\n%s", codeOf(res), text)
	}
	// A raw press on the field could start dragging its text (the field is at 8,29, 153x21);
	// a press on the page's empty margin carries nothing and works.
	if text, res := r.call("act", `{"action":"mouse","mouse":"down","x":60,"y":39}`); codeOf(res) != codeFieldEdit {
		t.Errorf("mouse down on the field: code %q, want %s:\n%s", codeOf(res), codeFieldEdit, text)
	}
	r.must("act", `{"action":"mouse","mouse":"down","x":600,"y":400}`)
	r.must("act", `{"action":"mouse","mouse":"up","x":600,"y":400}`)

	r.must("tabs", `{"action":"new","url":"https://evil.test/sec4/paste"}`) // the new tab is active
	for _, keys := range []string{"ControlOrMeta+V", "Control+V", "Meta+V", "Shift+Insert", "Meta+Alt+Shift+V"} {
		if text, res := r.call("act", `{"action":"press","target":"#t","keys":"`+keys+`"}`); codeOf(res) != "SECRET_EVALUATE_BLOCKED" {
			t.Errorf("press %s in a session that typed a secret: code %q, want SECRET_EVALUATE_BLOCKED:\n%s", keys, codeOf(res), text)
		}
	}
	// The other site is not covered: eval works there, and the field holds nothing.
	text, res := r.call("eval", `{"expression":"document.querySelector('#t').value.split('').reverse().join('') || 'empty'"}`)
	if res.IsError() || strings.Contains(text, reverse(reviewPass)) || !strings.Contains(text, "empty") {
		r.out.Reset()
		t.Errorf("eval on the other site's tab:\n%s", text)
	}
	// Copying there is the agent's own business: no secret is on that site.
	r.must("act", `{"action":"press","target":"#t","keys":"ControlOrMeta+A ControlOrMeta+C"}`)
}

// In a headless session that typed no secret, the clipboard is the browser's own and holds
// nothing of the user's: copy and paste work.
func TestReviewClipboardFreeWithoutSecrets(t *testing.T) {
	r := startRig(t)
	sec4ClipPages(r)
	r.must("open", `{"url":"https://evil.test/sec4/paste"}`)
	r.must("act", `{"action":"press","target":"#t","keys":"ControlOrMeta+C"}`)
	r.must("act", `{"action":"press","target":"#t","keys":"ControlOrMeta+V"}`)
}
