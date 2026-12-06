package agent

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// A field is the tool's own only while what it holds is what the tool's input accounts for. A
// page that writes into the field from its handler for that same input (an inline-completing
// combobox, aria-autocomplete="both", that completes from values entered elsewhere in the form)
// puts the typed secret there inside the tool's own input: the field is then not the tool's, so
// it is hidden and takes no editing key.

func sec9KnownPages(r *rig) {
	page := func(path, body string) {
		r.svcSite.HandleFunc("app.test", "GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Known</title>`+body)
		})
	}
	// #b completes what is typed into it from the value of #key.
	page("/sec9/inline", `<input id="key" aria-label="Key"><input id="b" aria-label="Recent" role="combobox" aria-autocomplete="both">
<script>var b=document.getElementById('b'),k=document.getElementById('key');
b.addEventListener('input',function(e){if(e.inputType!=='insertText')return;var v=b.value,s=k.value;
if(v&&s.indexOf(v)===0&&s!==v){b.value=s;b.setSelectionRange(v.length,s.length)}});</script>`)
	// #b is rewritten by the page, once five characters were typed, to the inside of #key's
	// value; #c formats what is typed (upper case); #d is a plain field, and #e an editor.
	page("/sec9/mirror", `<input id="key" aria-label="Key"><input id="b" aria-label="Mirror"><input id="c" aria-label="Shout">
<input id="d" aria-label="Plain"><div id="e" contenteditable="true" aria-label="Editor" style="min-height:30px;border:1px solid #999"></div>
<button id="lb" aria-labelledby="b">.</button>
<script>var k=document.getElementById('key'),b=document.getElementById('b'),c=document.getElementById('c');
b.addEventListener('input',function(){if(b.value.length>=5)b.value=k.value.slice(1,-1)});
c.addEventListener('input',function(){c.value=c.value.toUpperCase()});</script>`)
}

func TestReviewInlineCompletionStaysUnknown(t *testing.T) {
	r := startRig(t)
	sec9KnownPages(r)
	r.must("open", `{"url":"https://app.test/sec9/inline"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	r.must("act", `{"action":"type","target":"#b","text":"R"}`) // the page completes it to the secret
	mustRefuseEdit(t, r, "keys in a field the page completed to the secret", "act",
		`{"action":"press","target":"#b","keys":"End Backspace Home Delete"}`)
	mustRefuseEdit(t, r, "one more character in the completed field", "act", `{"action":"type","target":"#b","text":"e"}`)
	snap := r.must("snapshot", `{"mode":"full"}`)
	if strings.Contains(snap, sec7Inner()) {
		t.Errorf("the snapshot shows all but the two end characters of the typed secret:\n%s", snap)
	}
	if strings.Count(snap, "••••••") < 2 {
		t.Errorf("the completed field is not shown as a hidden value:\n%s", snap)
	}
	noRun(t, r, "after the page completed the tool's input to the secret")
	// A fill replaces what the page completed; the page completes nothing for this text, so the
	// field is the tool's own again.
	r.must("fill", `{"target":"#b","value":"zebra"}`)
	r.must("act", `{"action":"press","target":"#b","keys":"End Backspace"}`)
	if snap := r.must("snapshot", `{"mode":"full"}`); !strings.Contains(snap, "zebr") {
		t.Errorf("the field the tool filled is not shown:\n%s", snap)
	}
	noRun(t, r, "after the fill")
}

// A field the tool types into character by character stays its own: every key is accounted
// for, in an input and in an editable element, with deleting and caret keys between.
func TestReviewKnownFieldTypedCharByCharStaysKnown(t *testing.T) {
	r := startRig(t)
	sec9KnownPages(r)
	r.must("open", `{"url":"https://app.test/sec9/mirror"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	for _, c := range "hello" {
		r.must("act", `{"action":"type","target":"#d","text":"`+string(c)+`"}`)
	}
	r.must("act", `{"action":"press","target":"#d","keys":"Backspace ArrowLeft ArrowLeft x Home Shift+Y End Space w"}`)
	r.must("fill", `{"target":"#d","value":"!","append":true}`)
	for _, c := range "note" {
		r.must("act", `{"action":"type","target":"#e","text":"`+string(c)+`"}`)
	}
	r.must("act", `{"action":"press","target":"#e","keys":"Backspace s"}`)
	snap := r.must("snapshot", `{"mode":"full"}`)
	if !strings.Contains(snap, "Yhexll w!") || !strings.Contains(snap, "nots") {
		t.Errorf("the text the tool typed key by key is not shown:\n%s", snap)
	}
	// read is refused while a field holds the secret whole; either way it shows none of it.
	r.call("read", `{"format":"html"}`)
	noRun(t, r, "typing the tool's own text")
}

// No message repeats what a field holds unless it is the text the tool sent: the page may have
// put a secret there in a form no masking knows.
func TestReviewReadBackMessagesCarryNoFieldText(t *testing.T) {
	r := startRig(t)
	sec9KnownPages(r)
	r.must("open", `{"url":"https://app.test/sec9/mirror"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>"}`)
	// The page replaces the text of this fill with the inside of the secret: the fill fails
	// its check, and says so without the text.
	text, res := r.call("fill", `{"target":"#b","value":"hello"}`)
	if !res.IsError() {
		t.Errorf("a fill the page rewrote did not fail its check:\n%s", text)
	}
	if strings.Contains(text, sec7Inner()) {
		t.Errorf("the failed fill repeats what the page put in the field:\n%s", text)
	}
	// The field is not the tool's own: hidden, locked, and left out of the names made from it.
	mustRefuseEdit(t, r, "keys in the field the page rewrote", "act", `{"action":"press","target":"#b","keys":"End Backspace"}`)
	r.must("act", `{"action":"focus","target":"#lb"}`)
	r.call("act", `{"action":"type","text":"zz"}`) // not a text field: the refusal names the element
	r.call("click", `{"target":"#lb"}`)
	r.must("act", `{"action":"hover","target":"#lb"}`)
	r.must("snapshot", `{}`)
	r.must("snapshot", `{"mode":"full"}`)
	// A page that only reformats the tool's own text: the field shows what the tool typed.
	text = r.must("fill", `{"target":"#c","value":"loud words"}`)
	if !strings.Contains(text, "LOUD WORDS") {
		t.Errorf("the reformatted text of the tool's own fill is not reported:\n%s", text)
	}
	noRun(t, r, "messages about fields")
}
