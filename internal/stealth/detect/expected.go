package detect

import "maps"

// expectedFailures are checks that fail today: product findings, each with its cause, by mode
// ("headless", "headed") and by mode/GOOS ("headless/windows"). Such a check may fail without the
// run counting as a regression; every other check must pass, be known or not apply. When the
// product is fixed, the entry goes. The real-browser tests and `reya-browser doctor --stealth`
// both read this table.
var expectedFailures = map[string]map[string]string{
	"headless": {},
	"headed":   {},
	// The headless identity takes the platform version from the host: the kernel release on
	// Linux, nothing on Windows. A real browser reports the empty string on Linux and its
	// Universal API contract version on Windows.
	"headless/windows": {
		"identity.platform-version": "the headless identity presents an empty Windows platform version; " +
			"a real Windows Chrome reports its Universal API contract version",
	},
}

// ExpectedFailures returns the checks that are known to fail in mode ("headless" or "headed") on
// goos, each with its cause. The map is a copy.
func ExpectedFailures(mode, goos string) map[string]string {
	out := map[string]string{}
	for _, key := range []string{mode, mode + "/" + goos} {
		maps.Copy(out, expectedFailures[key])
	}
	return out
}

// ExpectedFailure reports whether the check id is known to fail in mode on goos, and why.
func ExpectedFailure(mode, goos, id string) (reason string, ok bool) {
	for _, key := range []string{mode, mode + "/" + goos} {
		if r, ok := expectedFailures[key][id]; ok {
			return r, true
		}
	}
	return "", false
}
