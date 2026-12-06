package session

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

// A throwaway profile starts with the browser's autofill and autocomplete off: a value typed into
// a submitted form is not kept and offered back in another page's field.
func TestEphemeralProfileHasAutofillOff(t *testing.T) {
	root := t.TempDir()
	e, err := newEphemeralDir(root, "s_autofill")
	if err != nil {
		t.Fatal(err)
	}
	defer e.remove(slog.New(slog.DiscardHandler))
	raw, err := os.ReadFile(filepath.Join(e.userData(), "Default", "Preferences"))
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Autofill map[string]any `json:"autofill"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	if p.Autofill["profile_enabled"] != false || p.Autofill["credit_card_enabled"] != false {
		t.Fatalf("autofill prefs = %v", p.Autofill)
	}
}
