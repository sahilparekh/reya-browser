package detect

import "testing"

// The expected failures are looked up by mode and by mode/GOOS, and ExpectedFailures returns a
// copy.
func TestExpectedFailures(t *testing.T) {
	saved := expectedFailures
	t.Cleanup(func() { expectedFailures = saved })
	expectedFailures = map[string]map[string]string{
		"headless":         {"a.mode": "in every headless run"},
		"headless/windows": {"a.goos": "in headless runs on Windows"},
	}
	if r, ok := ExpectedFailure("headless", "windows", "a.goos"); !ok || r == "" {
		t.Error("a mode/GOOS entry is not found")
	}
	if _, ok := ExpectedFailure("headless", "darwin", "a.mode"); !ok {
		t.Error("a mode entry is not found")
	}
	for _, c := range [][2]string{{"headless", "darwin"}, {"headed", "windows"}} {
		if _, ok := ExpectedFailure(c[0], c[1], "a.goos"); ok {
			t.Errorf("%s/%s: listed", c[0], c[1])
		}
	}
	m := ExpectedFailures("headless", "windows")
	if len(m) != 2 {
		t.Fatalf("headless/windows: %v", m)
	}
	m["x"] = "y"
	if _, ok := ExpectedFailure("headless", "windows", "x"); ok {
		t.Error("ExpectedFailures returned the table itself")
	}
}

// The Windows platform version is no longer a known failure: the identity reports the
// Universal API contract version there.
func TestNoWindowsPlatformVersionFailure(t *testing.T) {
	if _, ok := ExpectedFailure("headless", "windows", "identity.platform-version"); ok {
		t.Error("the headless Windows platform version is still listed")
	}
}
