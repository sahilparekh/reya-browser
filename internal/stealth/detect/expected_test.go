package detect

import "testing"

// The expected failures are looked up by mode and by mode/GOOS, and ExpectedFailures returns a
// copy.
func TestExpectedFailures(t *testing.T) {
	if r, ok := ExpectedFailure("headless", "windows", "identity.platform-version"); !ok || r == "" {
		t.Error("the headless Windows platform version is not a known limitation")
	}
	for _, c := range [][2]string{{"headless", "darwin"}, {"headed", "windows"}} {
		if _, ok := ExpectedFailure(c[0], c[1], "identity.platform-version"); ok {
			t.Errorf("%s/%s: listed", c[0], c[1])
		}
	}
	m := ExpectedFailures("headless", "windows")
	if len(m) != 1 {
		t.Fatalf("headless/windows: %v", m)
	}
	m["x"] = "y"
	if _, ok := ExpectedFailure("headless", "windows", "x"); ok {
		t.Error("ExpectedFailures returned the table itself")
	}
}
