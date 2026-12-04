package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

// The JSON envelope now carries Text, but never the inline image, and the text rendering is
// unchanged: Text replaces Data there.
func TestReviewEnvelopeTextAndImage(t *testing.T) {
	r := &Result{OK: true, Text: "line one\nline two", Data: map[string]any{"k": "data-only"},
		Image: &Image{MIME: "image/png", Data: []byte("PNGBYTES-should-not-appear")}}
	js := Render(r, ModeJSON)
	var env map[string]any
	if err := json.Unmarshal([]byte(js), &env); err != nil {
		t.Fatal(err)
	}
	if env["text"] != "line one\nline two" {
		t.Errorf("text missing from the envelope: %s", js)
	}
	if strings.Contains(js, "PNGBYTES") || strings.Contains(js, "UE5HQllURVM") || env["image"] != nil {
		t.Errorf("the image reached the envelope: %s", js)
	}
	txt := Render(r, ModeText)
	if !strings.Contains(txt, "line two") || strings.Contains(txt, "data-only") {
		t.Errorf("text rendering changed: %q", txt)
	}
	if js := Render(&Result{OK: true}, ModeJSON); strings.Contains(js, `"text"`) {
		t.Errorf("an empty Text is serialised: %s", js)
	}
}
