package stealth

import (
	"runtime"
	"strconv"
	"strings"
)

// Operating systems a persona can belong to (Host.OS).
const (
	OSMacOS   = "macos"
	OSLinux   = "linux"
	OSWindows = "windows"
)

// Host is what the persona and the user agent take from the real machine.
// Nothing here is ever changed: a browser on this host claims exactly these.
type Host struct {
	// OS is OSMacOS, OSLinux or OSWindows.
	OS string `json:"os"`
	// Arch is the machine's CPU architecture in Go's spelling (arm64, amd64,
	// 386, arm). It is read from the machine, not from this program's build: an
	// amd64 build translated on Apple silicon still reports arm64, as Chrome
	// does.
	Arch string `json:"arch"`
	// OSVersion is the system's version: the product version on macOS
	// (26.6.2), the kernel release on Linux (6.8.0), and on Windows the
	// Universal API contract version Chrome reports there (15.0.0 on
	// Windows 11), not the kernel's 10.0.<build>. Empty when unknown. On
	// macOS and Windows the browser reports it as its platform version; on
	// Linux a real browser reports none, so it is not presented there.
	OSVersion string `json:"os_version,omitempty"`
}

// DetectHost reads the Host of the running system. On an operating system
// other than macOS, Linux and Windows, OS is the Go name of the system
// ("freebsd"), which Derive, BuildUserAgent and NewIdentity refuse with
// CodeHostUnsupported rather than claim another OS.
func DetectHost() Host {
	return Host{OS: hostOS(runtime.GOOS), Arch: machineArch(), OSVersion: normalizeVersion3(osVersion())}
}

func hostOS(goos string) string {
	switch goos {
	case "darwin":
		return OSMacOS
	case "windows":
		return OSWindows
	case "linux":
		return OSLinux
	default:
		return goos
	}
}

// archFromMachine maps a uname machine name to Go's spelling; ok is false
// for names it does not know.
func archFromMachine(m string) (arch string, ok bool) {
	switch m {
	case "x86_64", "amd64":
		return "amd64", true
	case "aarch64", "arm64", "aarch64_be", "armv8b", "armv8l":
		return "arm64", true
	case "i386", "i486", "i586", "i686", "x86":
		return "386", true
	}
	if strings.HasPrefix(m, "armv") || m == "arm" {
		return "arm", true
	}
	return "", false
}

// normalizeVersion3 keeps the leading numeric dotted part of v and pads or
// trims it to three components ("15.5" -> "15.5.0", "6.8.0-45-generic" ->
// "6.8.0"), the form Chrome reports. Anything unparsable gives "".
func normalizeVersion3(v string) string {
	v = strings.TrimSpace(v)
	var parts []string
	for _, p := range strings.SplitN(v, ".", 4) {
		end := 0
		for end < len(p) && p[end] >= '0' && p[end] <= '9' {
			end++
		}
		if end == 0 {
			break
		}
		parts = append(parts, p[:end])
		if end < len(p) || len(parts) == 3 {
			break
		}
	}
	if len(parts) == 0 {
		return ""
	}
	for len(parts) < 3 {
		parts = append(parts, "0")
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return ""
		}
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ".")
}
