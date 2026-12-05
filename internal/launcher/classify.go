package launcher

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
)

var missingLibRE = regexp.MustCompile(`error while loading shared libraries: ([^\s:]+)`)

// debianPackages maps shared-library name prefixes to the Debian/Ubuntu
// packages that provide them.
var debianPackages = []struct{ prefix, pkg string }{
	{"libnss3", "libnss3"}, {"libnssutil3", "libnss3"}, {"libsmime3", "libnss3"},
	{"libnspr4", "libnspr4"}, {"libplc4", "libnspr4"}, {"libplds4", "libnspr4"},
	{"libatk-1.0", "libatk1.0-0"}, {"libatk-bridge-2.0", "libatk-bridge2.0-0"},
	{"libatspi", "libatspi2.0-0"}, {"libcups", "libcups2"}, {"libdrm", "libdrm2"},
	{"libgbm", "libgbm1"}, {"libasound", "libasound2"}, {"libxkbcommon", "libxkbcommon0"},
	{"libXcomposite", "libxcomposite1"}, {"libXdamage", "libxdamage1"}, {"libXfixes", "libxfixes3"},
	{"libXrandr", "libxrandr2"}, {"libXext", "libxext6"}, {"libX11", "libx11-6"},
	{"libxcb", "libxcb1"}, {"libxshmfence", "libxshmfence1"},
	{"libpango-1.0", "libpango-1.0-0"}, {"libcairo", "libcairo2"},
	{"libdbus-1", "libdbus-1-3"}, {"libglib-2.0", "libglib2.0-0"}, {"libgio-2.0", "libglib2.0-0"},
	{"libgobject-2.0", "libglib2.0-0"}, {"libgtk-3", "libgtk-3-0"}, {"libexpat", "libexpat1"},
	{"libudev", "libudev1"}, {"libvulkan", "libvulkan1"},
}

func packageFor(lib string) string {
	for _, d := range debianPackages {
		if strings.HasPrefix(lib, d.prefix) {
			return d.pkg
		}
	}
	return ""
}

// classifyStartFailure turns a browser that exited during start-up into an
// agent-facing error. exited is false when the process was still running
// (the pipe closed without an exit).
func classifyStartFailure(tail string, exit Exit, exited bool) error {
	status := "closed the debugging pipe"
	if exited {
		status = "exited during start-up (" + exit.String() + ")"
	}
	last := lastLine(tail)
	withLast := func(msg string) string {
		if last != "" {
			return msg + "; its last output: " + last
		}
		return msg
	}

	if m := missingLibRE.FindAllStringSubmatch(tail, -1); len(m) > 0 {
		var libs, pkgs []string
		for _, x := range m {
			if !slices.Contains(libs, x[1]) {
				libs = append(libs, x[1])
			}
			if p := packageFor(x[1]); p != "" && !slices.Contains(pkgs, p) {
				pkgs = append(pkgs, p)
			}
		}
		hint := "Install the missing libraries with your package manager, or install the Google Chrome package, which pulls them in."
		if len(pkgs) > 0 {
			hint = "Install the missing libraries: sudo apt install " + strings.Join(pkgs, " ") +
				" (Debian/Ubuntu), or install the Google Chrome package, which pulls them in."
		}
		return action.New(browser.CodeLaunchFailed,
			fmt.Sprintf("the browser %s: missing shared libraries %s", status, strings.Join(libs, ", ")), hint)
	}
	switch {
	case strings.Contains(tail, "Running as root without --no-sandbox is not supported"):
		return action.New(browser.CodeLaunchFailed, withLast("the browser "+status+": it refuses to run as root with its sandbox on"),
			"Run Reya Browser as a normal user. Disabling the sandbox (--no-sandbox with allow_unsafe_args) makes the browser easier to detect and less safe.")
	case strings.Contains(tail, "No usable sandbox"),
		strings.Contains(tail, "Failed to move to new namespace"),
		strings.Contains(tail, "setuid sandbox"),
		strings.Contains(tail, "apparmor"),
		strings.Contains(tail, "AppArmor"):
		return action.New(browser.CodeLaunchFailed, withLast("the browser "+status+": its sandbox could not start"),
			"This Linux restricts unprivileged user namespaces (kernel.apparmor_restrict_unprivileged_userns=1), which the sandbox needs. "+
				"Use the system Google Chrome package, which ships an AppArmor profile, or ask an administrator to allow user namespaces for the browser.")
	case strings.Contains(tail, "Missing X server or $DISPLAY"),
		strings.Contains(tail, "cannot open display"),
		strings.Contains(tail, "Cannot open display"):
		return action.New(browser.CodeDisplayUnavailable, withLast("the browser "+status+": no display is available"),
			"Launch with headless:true, or run under a display (set DISPLAY, or use xvfb-run).")
	case strings.Contains(tail, "profile appears to be in use"),
		strings.Contains(tail, "ProcessSingleton"):
		return action.New(browser.CodeLaunchFailed, withLast("the browser "+status+": the profile is in use by another browser"),
			"Close the other browser that uses this profile, or use another profile.")
	}
	return action.New(browser.CodeLaunchFailed, withLast("the browser "+status),
		"Retry once; if it fails again, check that the browser starts on its own and that its profile directory is writable.")
}

func lastLine(s string) string {
	s = strings.TrimRight(s, "\r\n\t ")
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	s = strings.TrimSpace(s)
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}
