package profile

import "testing"

// The user's own value of an owned preference comes back once Reya Browser no longer needs the
// key, even when the value it wanted changed between starts (another proxy or persona), and a
// key that was absent before goes away again.
func TestReviewOwnedPrefsRestoreAfterWantedValueChanged(t *testing.T) {
	ud, rec := cleanupUserData(t)
	if err := MergePrefs(ud, map[string]any{cleanupPolicy: "default"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"disable_non_proxied_udp", "disable_non_proxied_udp", "default_public_interface_only"} {
		if err := ApplyOwnedPrefs(ud, rec, map[string]any{cleanupPolicy: want, "intl.accept_languages": want}); err != nil {
			t.Fatal(err)
		}
		if v := cleanupWebRTC(t, ud); v != want {
			t.Fatalf("the owned key holds %v, want %s", v, want)
		}
	}
	if err := ApplyOwnedPrefs(ud, rec, nil); err != nil {
		t.Fatal(err)
	}
	if v := cleanupWebRTC(t, ud); v != "default" {
		t.Errorf("the user's own value was not restored: %v", v)
	}
	if l, _ := readPrefsMap(t, ud)["intl"].(map[string]any); l != nil && l["accept_languages"] != nil {
		t.Errorf("a key that was absent before is left: %v", l)
	}
}
