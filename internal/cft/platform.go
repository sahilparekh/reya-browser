package cft

import (
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Platform is a Chrome for Testing platform key as it appears in the index.
type Platform string

// Platforms this package installs. The index also lists win32, which Reya
// Browser does not run on.
const (
	PlatformMacARM64   Platform = "mac-arm64"
	PlatformMacX64     Platform = "mac-x64"
	PlatformLinux64    Platform = "linux64"
	PlatformLinuxARM64 Platform = "linux-arm64"
	PlatformWin64      Platform = "win64"
	PlatformWinARM64   Platform = "win-arm64"
)

// PlatformFor maps a GOOS/GOARCH pair to its platform key. Pairs with no
// official build (linux/386, freebsd, windows/386, ...) give a
// CodePlatformUnsupported error whose cause is *UnsupportedPlatformError.
//
// linux-arm64 has been published since 153.0.8001.0; for older versions
// Resolve reports the platform as unsupported for that version. The same
// applies to win-arm64 for versions the index publishes no build of.
func PlatformFor(goos, goarch string) (Platform, error) {
	switch goos + "/" + goarch {
	case "darwin/arm64":
		return PlatformMacARM64, nil
	case "darwin/amd64":
		return PlatformMacX64, nil
	case "linux/amd64":
		return PlatformLinux64, nil
	case "linux/arm64":
		return PlatformLinuxARM64, nil
	case "windows/amd64":
		return PlatformWin64, nil
	case "windows/arm64":
		return PlatformWinARM64, nil
	}
	return "", unsupported(&UnsupportedPlatformError{GOOS: goos, GOARCH: goarch})
}

// HostPlatform is PlatformFor(runtime.GOOS, runtime.GOARCH).
func HostPlatform() (Platform, error) { return PlatformFor(runtime.GOOS, runtime.GOARCH) }

func (p Platform) valid() bool {
	switch p {
	case PlatformMacARM64, PlatformMacX64, PlatformLinux64, PlatformLinuxARM64, PlatformWin64, PlatformWinARM64:
		return true
	}
	return false
}

func (p Platform) isMac() bool { return strings.HasPrefix(string(p), "mac-") }

func (p Platform) isWindows() bool { return strings.HasPrefix(string(p), "win") }

// ExecutableRel is the browser executable's path inside an unpacked archive,
// slash-separated, e.g. "chrome-linux64/chrome" or
// "chrome-mac-arm64/Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing"
// or "chrome-win64/chrome.exe".
func (p Platform) ExecutableRel() string {
	top := "chrome-" + string(p)
	if p.isMac() {
		return top + "/Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing"
	}
	if p.isWindows() {
		return top + "/chrome.exe"
	}
	return top + "/chrome"
}

func (p Platform) executable(root string) string {
	return filepath.Join(root, filepath.FromSlash(p.ExecutableRel()))
}

// version is a parsed four-part Chrome version.
type version [4]int

func parseVersion(s string) (version, bool) {
	var v version
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return v, false
	}
	for i, p := range parts {
		if p == "" || len(p) > 9 {
			return v, false
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || strconv.Itoa(n) != p {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

func (v version) less(o version) bool {
	for i := range v {
		if v[i] != o[i] {
			return v[i] < o[i]
		}
	}
	return false
}

// compareVersions orders two version strings; unparsable ones sort first.
func compareVersions(a, b string) int {
	va, oka := parseVersion(a)
	vb, okb := parseVersion(b)
	switch {
	case !oka && !okb:
		return strings.Compare(a, b)
	case !oka:
		return -1
	case !okb:
		return 1
	case va.less(vb):
		return -1
	case vb.less(va):
		return 1
	}
	return 0
}

func majorOf(s string) int {
	v, ok := parseVersion(s)
	if !ok {
		return 0
	}
	return v[0]
}
