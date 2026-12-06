package console

import (
	"encoding/json"
	"strings"
	"testing"
)

// The browser shortens a long value in an object's preview before anything here sees it: a
// string to its first fifty and last forty-nine characters around an ellipsis, a description
// to its start. Either cut can leave the start or the end of a secret that masking, which knows
// whole values only, would let through, so a preview value as long as a cut one is not shown.
// The rule goes by length alone: shorter values are printed as they are.
func TestPreviewValueTheBrowserShortenedIsNotShown(t *testing.T) {
	const v = "Rev1ew-Host-Secret-Value-42"
	long := strings.Repeat("x", 40) + v + strings.Repeat("y", 140)
	cut := long[:50] + "…" + long[len(long)-49:] // as the browser gives it: 100 characters
	var o remoteObject
	raw := `{"type":"object","preview":{"properties":[
		{"name":"k","type":"string","value":` + quote(t, cut) + `},
		{"name":"short","type":"string","value":"ok"},
		{"name":"err","type":"object","value":` + quote(t, strings.Repeat("e", 99)+"…") + `},
		{"name":"n","type":"number","value":"7"}]}}`
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		t.Fatal(err)
	}
	got := formatArg(o)
	if strings.Contains(got, v[:6]) || strings.Contains(got, "xxxx") || strings.Contains(got, "eeee") {
		t.Errorf("a shortened preview value is shown: %s", got)
	}
	if want := `{k: (long value, not shown), short: "ok", err: (long value, not shown), n: 7}`; got != want {
		t.Errorf("formatArg:\n got %s\nwant %s", got, want)
	}
	// One character under the browser's cut length is a whole value.
	if s := strings.Repeat("a", 99); previewValue(s) != s {
		t.Error("a value shorter than a cut one was not shown")
	}
}

func quote(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
