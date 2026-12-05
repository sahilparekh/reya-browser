package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/tools"
)

// FuzzParse feeds arbitrary words and stdin to the argument parser: it must not panic, and what
// it returns must be a JSON object.
func FuzzParse(f *testing.F) {
	for _, s := range []string{"@e1\x00hello", "--block\x00images", "--args\x00{\"a\":1}", "-\x00-", "--\x00--json", "--x=\x00=", "--steps\x00[", "-5\x001e999"} {
		f.Add(s, "stdin")
	}
	all := tools.Default().All()
	f.Fuzz(func(t *testing.T, joined, stdin string) {
		words := strings.Split(joined, "\x00")
		for _, s := range all {
			b, _, err := Parse(s, words, strings.NewReader(stdin))
			if err != nil {
				continue
			}
			var m map[string]any
			if json.Unmarshal(b, &m) != nil {
				t.Fatalf("%s %q: not a JSON object: %s", s.Name, words, b)
			}
		}
	})
}
