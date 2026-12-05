package profile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

func readPrefsMap(t *testing.T, userData string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(userData, "Default", "Preferences"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// Owned preferences are taken out once no longer wanted, unless the user changed them since.
func TestApplyOwnedPrefs(t *testing.T) {
	dir := t.TempDir()
	ud := filepath.Join(dir, "user-data")
	if err := os.Mkdir(ud, 0o700); err != nil {
		t.Fatal(err)
	}
	rec := filepath.Join(dir, "owned-prefs.json")
	if err := MergePrefs(ud, map[string]any{"browser.theme": "dark"}); err != nil {
		t.Fatal(err)
	}
	if err := ApplyOwnedPrefs(ud, rec, map[string]any{"webrtc.ip_handling_policy": "disable_non_proxied_udp",
		"intl.accept_languages": "de-DE,de"}); err != nil {
		t.Fatal(err)
	}
	if m := permtest.Perm(t, rec); m != 0o600 {
		t.Fatalf("record mode %v", m)
	}
	// The user changes the language in the browser.
	if err := MergePrefs(ud, map[string]any{"intl.accept_languages": "fr-FR"}); err != nil {
		t.Fatal(err)
	}
	if err := ApplyOwnedPrefs(ud, rec, nil); err != nil {
		t.Fatal(err)
	}
	m := readPrefsMap(t, ud)
	if w, _ := m["webrtc"].(map[string]any); w != nil && w["ip_handling_policy"] != nil {
		t.Errorf("the WebRTC key is still there: %v", w)
	}
	if l, _ := m["intl"].(map[string]any); l == nil || l["accept_languages"] != "fr-FR" {
		t.Errorf("the user's language was clobbered: %v", m["intl"])
	}
	if b, _ := m["browser"].(map[string]any); b == nil || b["theme"] != "dark" {
		t.Errorf("another key was lost: %v", m["browser"])
	}
	if _, err := os.Stat(rec); !os.IsNotExist(err) {
		t.Errorf("the record is left with nothing in it: %v", err)
	}
}
