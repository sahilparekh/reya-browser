package profile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

func TestMergePrefs(t *testing.T) {
	ud := t.TempDir()
	path := prefsPath(ud)
	if err := MergePrefs(ud, map[string]any{"intl.accept_languages": "de-DE,de", "webrtc.ip_handling_policy": "disable_non_proxied_udp"}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != `{"intl":{"accept_languages":"de-DE,de"},"webrtc":{"ip_handling_policy":"disable_non_proxied_udp"}}` {
		t.Errorf("%s", raw)
	}
	// After the pre-launch cleanup, merged keys sit next to the cleanup's own; numbers keep their text.
	if err := os.WriteFile(path, []byte(`{"intl":{"selected_languages":"en"},"x":12345678901234567890}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SanitizePrefs(ud); err != nil {
		t.Fatal(err)
	}
	if err := MergePrefs(ud, map[string]any{"intl.accept_languages": "fr-FR,fr"}); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(path)
	for _, want := range []string{`"accept_languages":"fr-FR,fr"`, `"selected_languages":"en"`, "12345678901234567890", `"exit_type":"Normal"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("missing %s in %s", want, raw)
		}
	}
	if err := MergePrefs(ud, nil); err != nil {
		t.Error(err)
	}
}

func TestMergePrefsRefusesWithoutChanging(t *testing.T) {
	ud := t.TempDir()
	path := prefsPath(ud)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{`{"intl": `, `[1]`, `{"a":1} {"b":2}`, `{"intl":"en"}`} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := MergePrefs(ud, map[string]any{"intl.accept_languages": "de"}); action.CodeOf(err) != CodeIO {
			t.Errorf("%q: %v", content, err)
		}
		if raw, _ := os.ReadFile(path); string(raw) != content {
			t.Errorf("%q: the file changed", content)
		}
	}
	if err := MergePrefs(ud, map[string]any{"a..b": 1}); !errors.Is(err, ErrPrefKey) {
		t.Errorf("empty key part: %v", err)
	}
	if err := MergePrefs("relative", map[string]any{"a": 1}); err == nil {
		t.Error("a relative directory was accepted")
	}
	if err := MergePrefs(filepath.Join(ud, "missing"), map[string]any{"a": 1}); err == nil {
		t.Error("a missing directory was accepted")
	}
	link := filepath.Join(t.TempDir(), "link")
	permtest.Symlink(t, ud, link)
	if err := MergePrefs(link, map[string]any{"a": 1}); action.CodeOf(err) != CodePathRefused {
		t.Errorf("symlinked directory: %v", err)
	}
}
