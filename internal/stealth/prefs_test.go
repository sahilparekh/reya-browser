package stealth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
)

func TestWritePrefsMerges(t *testing.T) {
	udd := t.TempDir()
	path := filepath.Join(udd, "Default", "Preferences")
	if err := WritePrefs(udd, map[string]any{"intl.accept_languages": "de-DE,de,en-US,en"}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != `{"intl":{"accept_languages":"de-DE,de,en-US,en"}}` {
		t.Errorf("%s", raw)
	}
	// Existing keys and the exact text of numbers are kept.
	if err := os.WriteFile(path, []byte(`{"intl":{"selected_languages":"en"},"profile":{"exit_type":"Normal","content_settings":{"x":12345678901234567890}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WritePrefs(udd, map[string]any{"intl.accept_languages": "ja-JP,ja,en-US,en"}); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(path)
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	intl := got["intl"].(map[string]any)
	if intl["accept_languages"] != "ja-JP,ja,en-US,en" || intl["selected_languages"] != "en" ||
		!strings.Contains(string(raw), "12345678901234567890") || !strings.Contains(string(raw), `"exit_type":"Normal"`) {
		t.Errorf("%s", raw)
	}
	if err := WritePrefs(udd, nil); err != nil {
		t.Error(err)
	}
}

func TestWritePrefsRefuses(t *testing.T) {
	udd := t.TempDir()
	path := filepath.Join(udd, "Default", "Preferences")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{`{"intl": `, `[1]`, `{"a":1} {"b":2}`} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := WritePrefs(udd, map[string]any{"intl.accept_languages": "de"}); action.CodeOf(err) != CodePersonaIO {
			t.Errorf("%q: %v", content, err)
		}
		if raw, _ := os.ReadFile(path); string(raw) != content {
			t.Errorf("%q: file changed", content)
		}
	}
	if err := os.WriteFile(path, []byte(`{"intl":"en"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WritePrefs(udd, map[string]any{"intl.accept_languages": "de"}); action.CodeOf(err) != CodePersonaIO {
		t.Errorf("non-object parent: %v", err)
	}
	if err := WritePrefs(udd, map[string]any{"intl..x": "de"}); action.CodeOf(err) != CodePersonaInvalid {
		t.Errorf("empty key part: %v", err)
	}
	if err := WritePrefs("relative", map[string]any{"a": 1}); err == nil {
		t.Error("relative dir accepted")
	}
}
