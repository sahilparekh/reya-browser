package stealth

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

// The architecture is the machine's, not the Go binary's: an amd64 build
// running translated on Apple silicon must still report arm64, as Chrome
// there does.
func TestDetectHostArchIsTheMachines(t *testing.T) {
	var want string
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("sysctl", "-n", "hw.optional.arm64").Output()
		if err == nil && strings.TrimSpace(string(out)) == "1" {
			want = "arm64"
		} else {
			want = "amd64"
		}
	case "linux":
		out, err := exec.Command("uname", "-m").Output()
		if err != nil {
			t.Skip("uname:", err)
		}
		var ok bool
		if want, ok = archFromMachine(strings.TrimSpace(string(out))); !ok {
			t.Skipf("unknown machine %q", out)
		}
	default:
		t.Skip("no machine check on", runtime.GOOS)
	}
	if got := DetectHost().Arch; got != want {
		t.Errorf("DetectHost().Arch = %q, the machine is %q (binary built for %s)", got, want, runtime.GOARCH)
	}
}

func TestArchFromMachine(t *testing.T) {
	for in, want := range map[string]string{"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64",
		"i686": "386", "armv7l": "arm"} {
		if got, ok := archFromMachine(in); !ok || got != want {
			t.Errorf("%q: %q %v", in, got, ok)
		}
	}
	if _, ok := archFromMachine("mips"); ok {
		t.Error("mips accepted")
	}
}

func TestHostOSRefusesOtherUnix(t *testing.T) {
	for goos, want := range map[string]string{"darwin": OSMacOS, "linux": OSLinux, "windows": OSWindows} {
		if got := hostOS(goos); got != want {
			t.Errorf("%s: %s", goos, got)
		}
	}
	for _, goos := range []string{"freebsd", "openbsd"} {
		if _, err := Derive(Host{OS: hostOS(goos), Arch: "amd64"}, DeriveOptions{}); err == nil {
			t.Errorf("%s: persona derived", goos)
		}
	}
}
