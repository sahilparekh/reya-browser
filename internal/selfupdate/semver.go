// Package selfupdate finds, verifies and installs new releases of the reya-browser binary, and
// runs the daily notify-only update check of the background service.
//
// Releases come from GitHub Releases, named as the release build names them: an archive
// reya-browser_<version>_<os>_<arch>.tar.gz per platform and a checksums.txt of SHA-256 sums.
// A download is installed only when its archive's sum matches checksums.txt. Releases are not
// signed, so nothing here verifies a signature.
package selfupdate

import (
	"strconv"
	"strings"
)

// Version is a parsed semantic version (major.minor.patch[-pre][+build]).
type Version struct {
	Major, Minor, Patch int
	// Pre is the pre-release part without its dash, such as "rc.1"; empty for a release.
	Pre string
}

// ParseVersion parses a version with or without a leading "v". Build metadata (+...) is
// ignored. Missing minor or patch parts are refused.
func ParseVersion(s string) (Version, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	s, _, _ = strings.Cut(s, "+")
	core, pre, hasPre := strings.Cut(s, "-")
	if hasPre && pre == "" {
		return Version{}, false
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return Version{}, false
	}
	var n [3]int
	for i, p := range parts {
		if p == "" || len(p) > 9 || (len(p) > 1 && p[0] == '0') {
			return Version{}, false
		}
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 {
			return Version{}, false
		}
		n[i] = v
	}
	if hasPre {
		for _, id := range strings.Split(pre, ".") {
			if id == "" || strings.Trim(id, "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz-") != "" {
				return Version{}, false
			}
			// A numeric identifier has no leading zero (01 and 1 would be different tags
			// of one version).
			if numeric(id) && len(id) > 1 && id[0] == '0' {
				return Version{}, false
			}
		}
	}
	return Version{Major: n[0], Minor: n[1], Patch: n[2], Pre: pre}, true
}

// String renders the version without a leading "v".
func (v Version) String() string {
	s := strconv.Itoa(v.Major) + "." + strconv.Itoa(v.Minor) + "." + strconv.Itoa(v.Patch)
	if v.Pre != "" {
		s += "-" + v.Pre
	}
	return s
}

// Tag is the release tag of the version, "v" + String.
func (v Version) Tag() string { return "v" + v.String() }

// Compare orders versions by semantic version precedence: -1 when v < w, 0 when equal, 1 when
// v > w. A pre-release sorts before its release.
func (v Version) Compare(w Version) int {
	for _, d := range [3][2]int{{v.Major, w.Major}, {v.Minor, w.Minor}, {v.Patch, w.Patch}} {
		if d[0] != d[1] {
			if d[0] < d[1] {
				return -1
			}
			return 1
		}
	}
	switch {
	case v.Pre == w.Pre:
		return 0
	case v.Pre == "":
		return 1
	case w.Pre == "":
		return -1
	}
	a, b := strings.Split(v.Pre, "."), strings.Split(w.Pre, ".")
	for i := 0; i < len(a) && i < len(b); i++ {
		if c := comparePreID(a[i], b[i]); c != 0 {
			return c
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return 0
}

// numeric reports whether a pre-release identifier is a number: digits only. One with a hyphen,
// such as "-1", is alphanumeric.
func numeric(id string) bool {
	return id != "" && strings.Trim(id, "0123456789") == ""
}

// comparePreID compares one dot-separated pre-release identifier: numbers numerically and
// before alphanumeric identifiers, those in ASCII order.
func comparePreID(a, b string) int {
	na, nb := numeric(a), numeric(b)
	switch {
	case na && nb:
		// No leading zeros (ParseVersion refuses them): the longer number is the larger, and
		// numbers of one length compare as text, whatever their size.
		if len(a) != len(b) {
			if len(a) < len(b) {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	case na:
		return -1
	case nb:
		return 1
	}
	return strings.Compare(a, b)
}
