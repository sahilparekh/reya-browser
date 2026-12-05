package display

import (
	"bufio"
	"bytes"
	"os"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Error codes owned by this package. DISPLAY_UNAVAILABLE (browser.CodeDisplayUnavailable) is
// reported when display.mode is native and there is no display.
const (
	// CodeXvfbNotFound: a headed session needs a virtual display and Xvfb is not installed.
	CodeXvfbNotFound action.Code = "DISPLAY_XVFB_NOT_FOUND"
	// CodeStartFailed: Xvfb did not start, or did not accept an authorized connection in time.
	CodeStartFailed action.Code = "DISPLAY_START_FAILED"
	// CodeLost: the virtual display a session ran on ended.
	CodeLost action.Code = "DISPLAY_LOST"
	// CodeStartAborted: the caller was cancelled, or its deadline passed, while its display was
	// starting. The error wraps the context's error.
	CodeStartAborted action.Code = "DISPLAY_START_ABORTED"
)

// Event types published on the bus.
const (
	EventStarted = "display.started"
	EventStopped = "display.stopped"
	EventFailed  = "display.failed"
)

// Modes of display.mode.
const (
	ModeAuto    = "auto"
	ModeNative  = "native"
	ModeVirtual = "virtual"
	ModeOff     = "off"
)

// Xvfb package names per distribution family.
var xvfbPackages = []struct{ family, pkg, install string }{
	{"debian", "xvfb", "apt-get install xvfb"},
	{"fedora", "xorg-x11-server-Xvfb", "dnf install xorg-x11-server-Xvfb"},
	{"arch", "xorg-server-xvfb", "pacman -S xorg-server-xvfb"},
	{"alpine", "xvfb", "apk add xvfb"},
}

// familyOf maps an os-release ID to a distribution family.
var familyOf = map[string]string{
	"debian": "debian", "ubuntu": "debian", "linuxmint": "debian", "pop": "debian", "raspbian": "debian", "kali": "debian",
	"fedora": "fedora", "rhel": "fedora", "centos": "fedora", "rocky": "fedora", "almalinux": "fedora", "amzn": "fedora", "ol": "fedora",
	"arch": "arch", "manjaro": "arch", "endeavouros": "arch",
	"alpine": "alpine",
}

// osReleaseFiles are read, in order, to learn the distribution.
var osReleaseFiles = []string{"/etc/os-release", "/usr/lib/os-release"}

// distroFamily reads the distribution family from os-release text: its ID, else the first known
// entry of ID_LIKE. "" when unknown.
func distroFamily(osRelease []byte) string {
	var id, like string
	sc := bufio.NewScanner(bytes.NewReader(osRelease))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok {
			continue
		}
		v = strings.ToLower(strings.Trim(v, `"'`))
		switch k {
		case "ID":
			id = v
		case "ID_LIKE":
			like = v
		}
	}
	if f := familyOf[id]; f != "" {
		return f
	}
	for w := range strings.FieldsSeq(like) {
		if f := familyOf[w]; f != "" {
			return f
		}
	}
	return ""
}

// InstallHint says how to install Xvfb on this machine: the command for its distribution when it
// is known, else the package name for each common family.
func InstallHint() string {
	for _, p := range osReleaseFiles {
		if b, err := os.ReadFile(p); err == nil {
			return installHint(distroFamily(b))
		}
	}
	return installHint("")
}

func installHint(family string) string {
	for _, p := range xvfbPackages {
		if p.family == family {
			return "Install Xvfb (" + p.install + ")"
		}
	}
	return "Install Xvfb: package xvfb on Debian and Ubuntu, xorg-x11-server-Xvfb on Fedora and RHEL, " +
		"xorg-server-xvfb on Arch, xvfb on Alpine"
}

// xvfbMissing is the error of a headed start that needs Xvfb when it is not installed.
func xvfbMissing() error {
	return action.New(CodeXvfbNotFound,
		"a headed browser needs a display: there is none, and Xvfb (the virtual display) is not installed",
		InstallHint()+", then start the session again; or start it headless (headless: true).")
}
