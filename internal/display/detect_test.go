package display

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// listenUnix listens on path until the test ends.
func listenUnix(t *testing.T, path string) {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
}

// shortDir is a directory with a short path, for Unix sockets (macOS allows 104 bytes).
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "rbx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestParseX(t *testing.T) {
	for in, want := range map[string]struct {
		host string
		num  int
		ok   bool
	}{
		":0": {"", 0, true}, ":12.0": {"", 12, true}, "unix:3": {"unix", 3, true}, "localhost:10.0": {"localhost", 10, true},
		"[::1]:2": {"[::1]", 2, true}, "/tmp/launch-x/org.xquartz:0": {"/tmp/launch-x/org.xquartz", 0, true},
		"": {}, "0": {}, ":x": {}, ":-1": {}, "host::0": {}, ":99999": {},
	} {
		h, n, ok := parseX(in)
		if ok != want.ok || (ok && (h != want.host || n != want.num)) {
			t.Errorf("parseX(%q) = %q %d %v, want %+v", in, h, n, ok, want)
		}
	}
}

func TestDetect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("X11 and Wayland detection is never used on Windows (see TestDetectWindows)")
	}
	x11 := shortDir(t)
	listenUnix(t, filepath.Join(x11, "X5"))
	// A socket file nobody listens on any more: a server that was killed.
	l, err := net.Listen("unix", filepath.Join(x11, "X7"))
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
	run := shortDir(t)
	listenUnix(t, filepath.Join(run, "wayland-1"))

	probe := func(goos string, env map[string]string) Native {
		return detect(probeEnv{goos: goos, getenv: envOf(env), x11Dir: x11})
	}
	cases := []struct {
		name    string
		goos    string
		env     map[string]string
		kind    string
		problem string
	}{
		{"macOS always has one", "darwin", nil, KindMacOS, ""},
		{"nothing set", "linux", nil, "", ""},
		{"X socket answers", "linux", map[string]string{"DISPLAY": ":5"}, KindX11, ""},
		{"screen number", "linux", map[string]string{"DISPLAY": "unix:5.0"}, KindX11, ""},
		{"no socket", "linux", map[string]string{"DISPLAY": ":6"}, "", "no X server answers on " + filepath.Join(x11, "X6")},
		{"stale socket", "linux", map[string]string{"DISPLAY": ":7"}, "", "no X server answers"},
		{"garbage", "linux", map[string]string{"DISPLAY": "nonsense"}, "", "not an X display name"},
		{"wayland by name", "linux", map[string]string{"WAYLAND_DISPLAY": "wayland-1", "XDG_RUNTIME_DIR": run}, KindWayland, ""},
		{"wayland by path", "linux", map[string]string{"WAYLAND_DISPLAY": filepath.Join(run, "wayland-1")}, KindWayland, ""},
		{"wayland without runtime dir", "linux", map[string]string{"WAYLAND_DISPLAY": "wayland-1"}, "", "XDG_RUNTIME_DIR is not set"},
		{"wayland gone", "linux", map[string]string{"WAYLAND_DISPLAY": "wayland-9", "XDG_RUNTIME_DIR": run}, "", "no Wayland compositor"},
		{"stale X, live wayland", "linux", map[string]string{"DISPLAY": ":6", "WAYLAND_DISPLAY": "wayland-1", "XDG_RUNTIME_DIR": run}, KindWayland, ""},
	}
	for _, c := range cases {
		n := probe(c.goos, c.env)
		if n.Kind != c.kind || n.Found() != (c.kind != "") {
			t.Errorf("%s: got %+v, want kind %q", c.name, n, c.kind)
		}
		if c.problem != "" && !strings.Contains(strings.Join(n.Problems, "; "), c.problem) {
			t.Errorf("%s: problems %q lack %q", c.name, n.Problems, c.problem)
		}
		if n.String() == "" {
			t.Errorf("%s: no description", c.name)
		}
	}
	if n := probe("linux", map[string]string{"DISPLAY": ":5"}); n.Socket != filepath.Join(x11, "X5") || n.Name != ":5" {
		t.Errorf("x11: %+v", n)
	}

	// A display over TCP (SSH X forwarding uses localhost:10 and up).
	var tl net.Listener
	port := 0
	for p := 6100; p < 6200 && tl == nil; p++ {
		if l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p)); err == nil {
			tl, port = l, p
		}
	}
	if tl == nil {
		t.Skip("no free TCP port for the X-over-TCP case")
	}
	defer tl.Close()
	if n := probe("linux", map[string]string{"DISPLAY": fmt.Sprintf("127.0.0.1:%d", port-6000)}); n.Kind != KindX11 {
		t.Errorf("tcp display: %+v", n)
	}
	tl.Close()
	if n := probe("linux", map[string]string{"DISPLAY": fmt.Sprintf("127.0.0.1:%d", port-6000)}); n.Found() {
		t.Errorf("closed tcp display found: %+v", n)
	}
}

func TestInstallHint(t *testing.T) {
	for osr, want := range map[string]string{
		"NAME=\"Ubuntu\"\nID=ubuntu\nID_LIKE=debian\n": "apt-get install xvfb",
		"ID=debian\n": "apt-get install xvfb",
		"ID=\"rocky\"\nID_LIKE=\"rhel centos fedora\"\n": "dnf install xorg-x11-server-Xvfb",
		"ID=fedora\n":                          "dnf install xorg-x11-server-Xvfb",
		"ID=someel\nID_LIKE=\"rhel fedora\"\n": "dnf install xorg-x11-server-Xvfb",
		"ID=arch\n":                            "pacman -S xorg-server-xvfb",
		"ID=alpine\n":                          "apk add xvfb",
		"ID=opensuse-tumbleweed\nID_LIKE=\"opensuse suse\"\n": "xorg-server-xvfb on Arch",
		"":                        "xorg-x11-server-Xvfb on Fedora",
		"# a comment\nID=nixos\n": "package xvfb on Debian and Ubuntu",
		"PRETTY_NAME=\"Debian GNU/Linux 12 (bookworm)\"\nID=\"debian\"": "apt-get install xvfb",
	} {
		if got := installHint(distroFamily([]byte(osr))); !strings.Contains(got, want) {
			t.Errorf("%q: hint %q lacks %q", osr, got, want)
		}
	}
	// Unknown systems get every family's package name.
	all := installHint("")
	for _, p := range []string{"xvfb", "xorg-x11-server-Xvfb", "xorg-server-xvfb", "Alpine"} {
		if !strings.Contains(all, p) {
			t.Errorf("generic hint %q lacks %q", all, p)
		}
	}
	if InstallHint() == "" {
		t.Error("no hint on this machine")
	}
}
