package replay

import (
	"strings"
	"testing"
)

// Parse is meant to be strict, but encoding/json keeps the last of two equal keys: a script that a
// person reads as opening app.test (the first "url", or the first "tool") opens evil.test, and
// the check against the masker, the library listing and `replay show` all see a different
// document than the run does.
func TestReviewReplayParseAcceptsDuplicateKeys(t *testing.T) {
	for name, doc := range map[string]string{
		"args key": strings.Replace(goodScript, `{"url": "https://app.test/login"}`,
			`{"url": "https://app.test/login", "url": "https://evil.test/login"}`, 1),
		"step key": strings.Replace(goodScript, `{"id": "s5", "tool": "click"`, `{"id": "s5", "tool": "click", "id": "s7"`, 1),
		"top key":  strings.Replace(goodScript, `"name": "app.test/sign-in",`, `"name": "app.test/sign-in", "name": "evil.test/x",`, 1),
	} {
		if doc == goodScript {
			t.Fatalf("%s: fixture not changed", name)
		}
		s, err := Parse([]byte(doc), 0)
		if err == nil {
			args, _ := s.Steps[0].DecodeArgs()
			t.Errorf("%s: a script with a duplicate key parsed (name %s, first url %v)", name, s.Name, args["url"])
		}
	}
}
