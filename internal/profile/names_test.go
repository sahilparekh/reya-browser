package profile

import (
	"strings"
	"testing"
)

func TestNormalizeName(t *testing.T) {
	ok := map[string]string{
		"work": "work", "Work": "work", "WORK-2": "work-2", "a": "a", "0": "0", "a_b-c": "a_b-c",
		strings.Repeat("a", 64): strings.Repeat("a", 64),
	}
	for in, want := range ok {
		got, err := NormalizeName(in)
		if err != nil || got != want {
			t.Errorf("NormalizeName(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{
		"", "a/b", "../x", "..", ".", ".x", "-x", "_x", "a.b", "a b", "ephemeral", "Ephemeral",
		strings.Repeat("a", 65), "a\x00b", "Kork", "wörk", "a\\b", "~", "/abs",
	}
	for _, in := range bad {
		if got, err := NormalizeName(in); err == nil {
			t.Errorf("NormalizeName(%q) = %q, want an error", in, got)
		} else {
			wantCode(t, err, CodeNameInvalid)
		}
	}
}
