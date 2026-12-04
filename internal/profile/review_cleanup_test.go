package profile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Tests of the preferences Reya Browser owns (ApplyOwnedPrefs).

func cleanupUserData(t *testing.T) (ud, rec string) {
	t.Helper()
	dir := t.TempDir()
	ud = filepath.Join(dir, "user-data")
	if err := os.Mkdir(ud, 0o700); err != nil {
		t.Fatal(err)
	}
	return ud, filepath.Join(dir, "owned-prefs.json")
}

func cleanupWebRTC(t *testing.T, ud string) any {
	t.Helper()
	if w, _ := readPrefsMap(t, ud)["webrtc"].(map[string]any); w != nil {
		return w["ip_handling_policy"]
	}
	return nil
}

const cleanupPolicy = "webrtc.ip_handling_policy"

// A key the user removed in the meantime stays removed; a corrupt or non-regular record is an
// error that leaves the preferences file as it was.
func TestReviewOwnedPrefsEdges(t *testing.T) {
	ud, rec := cleanupUserData(t)
	if err := ApplyOwnedPrefs(ud, rec, map[string]any{cleanupPolicy: "disable_non_proxied_udp", "intl.accept_languages": "de-DE"}); err != nil {
		t.Fatal(err)
	}
	// The user removes the key (resets the setting).
	p := readPrefsMap(t, ud)
	delete(p["webrtc"].(map[string]any), "ip_handling_policy")
	raw, _ := json.Marshal(p)
	if err := os.WriteFile(prefsPath(ud), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ApplyOwnedPrefs(ud, rec, map[string]any{"intl.accept_languages": "de-DE"}); err != nil {
		t.Fatal(err)
	}
	if v := cleanupWebRTC(t, ud); v != nil {
		t.Errorf("a key the user removed came back: %v", v)
	}
	before, _ := os.ReadFile(prefsPath(ud))
	for _, c := range []struct {
		name  string
		setup func() error
	}{
		{"corrupt", func() error { return os.WriteFile(rec, []byte("{oops"), 0o600) }},
		{"symlink", func() error {
			_ = os.Remove(rec)
			return os.Symlink(prefsPath(ud), rec)
		}},
	} {
		name, setup := c.name, c.setup
		if err := setup(); err != nil {
			t.Fatal(err)
		}
		if err := ApplyOwnedPrefs(ud, rec, nil); err == nil {
			t.Errorf("%s record: no error", name)
		}
		if after, _ := os.ReadFile(prefsPath(ud)); string(after) != string(before) {
			t.Errorf("%s record: the preferences changed", name)
		}
	}
}

// A preference the user had set before Reya Browser needed it, to the very value it writes (a
// privacy-minded user who already keeps WebRTC on the proxy), is the user's own and stays once
// the proxy goes. A different value the user had is overwritten while the key is needed and
// restored afterwards.
func TestReviewOwnedPrefsKeepUsersOwnSetting(t *testing.T) {
	for _, users := range []string{"disable_non_proxied_udp", "default_public_interface_only"} {
		ud, rec := cleanupUserData(t)
		if err := MergePrefs(ud, map[string]any{cleanupPolicy: users}); err != nil {
			t.Fatal(err)
		}
		if err := ApplyOwnedPrefs(ud, rec, map[string]any{cleanupPolicy: "disable_non_proxied_udp"}); err != nil {
			t.Fatal(err)
		}
		if err := ApplyOwnedPrefs(ud, rec, nil); err != nil {
			t.Fatal(err)
		}
		if v := cleanupWebRTC(t, ud); v != users {
			t.Errorf("the user's own %s %q is now %v after the owned key was let go", cleanupPolicy, users, v)
		}
	}
}
