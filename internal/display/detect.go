package display

import (
	"net"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"time"
)

// Kinds of native display.
const (
	KindMacOS   = "macos"
	KindWindows = "windows"
	KindX11     = "x11"
	KindWayland = "wayland"
)

// DefaultX11Dir is where X servers put their Unix sockets.
const DefaultX11Dir = "/tmp/.X11-unix"

// detectTimeout bounds each connection attempt of Detect.
const detectTimeout = time.Second

// Native is the display a headed browser would use on its own.
type Native struct {
	// Kind is KindMacOS, KindWindows, KindX11 or KindWayland; "" when there is no usable display.
	Kind string `json:"kind,omitempty"`
	// Name is the DISPLAY or WAYLAND_DISPLAY value that was used.
	Name string `json:"name,omitempty"`
	// Socket is the socket (or host:port) that answered.
	Socket string `json:"socket,omitempty"`
	// Problems say why a variable that is set did not lead to a display.
	Problems []string `json:"problems,omitempty"`
}

// Found reports whether there is a usable display.
func (n Native) Found() bool { return n.Kind != "" }

// String describes the display for people.
func (n Native) String() string {
	switch n.Kind {
	case KindMacOS:
		return "the macOS display"
	case KindWindows:
		return "the Windows desktop"
	case KindX11:
		return "X display " + n.Name
	case KindWayland:
		return "Wayland display " + n.Name
	}
	if len(n.Problems) > 0 {
		return "no display (" + strings.Join(n.Problems, "; ") + ")"
	}
	return "no display (neither DISPLAY nor WAYLAND_DISPLAY is set)"
}

// probeEnv is what Detect reads; tests replace it.
type probeEnv struct {
	goos    string
	getenv  func(string) string
	x11Dir  string
	timeout time.Duration
}

func (e probeEnv) withDefaults() probeEnv {
	if e.goos == "" {
		e.goos = goruntime.GOOS
	}
	if e.getenv == nil {
		e.getenv = os.Getenv
	}
	if e.x11Dir == "" {
		e.x11Dir = DefaultX11Dir
	}
	if e.timeout <= 0 {
		e.timeout = detectTimeout
	}
	return e
}

// Detect finds the native display: on macOS and Windows always (the user's desktop); elsewhere an X server named by DISPLAY whose
// socket accepts a connection, else a Wayland compositor named by WAYLAND_DISPLAY whose socket
// does.
func Detect() Native { return detect(probeEnv{}) }

func detect(e probeEnv) Native {
	e = e.withDefaults()
	switch e.goos {
	case "darwin":
		return Native{Kind: KindMacOS}
	case "windows":
		return Native{Kind: KindWindows}
	}
	var n Native
	if d := e.getenv("DISPLAY"); d != "" {
		sock, err := e.dialX(d)
		if err == nil {
			return Native{Kind: KindX11, Name: d, Socket: sock}
		}
		n.Problems = append(n.Problems, "DISPLAY="+d+": "+err.Error())
	}
	if w := e.getenv("WAYLAND_DISPLAY"); w != "" {
		sock, err := e.dialWayland(w)
		if err == nil {
			return Native{Kind: KindWayland, Name: w, Socket: sock}
		}
		n.Problems = append(n.Problems, "WAYLAND_DISPLAY="+w+": "+err.Error())
	}
	return n
}

// errUnreachable is a display whose socket does not answer.
type errUnreachable struct{ what string }

func (e errUnreachable) Error() string { return e.what }

// parseX splits an X display name, "[host]:N[.S]", into its host and display number.
func parseX(d string) (host string, num int, ok bool) {
	i := strings.LastIndexByte(d, ':')
	if i < 0 {
		return "", 0, false
	}
	host, rest := d[:i], d[i+1:]
	if strings.HasSuffix(host, ":") { // DECnet "host::N"
		return "", 0, false
	}
	if j := strings.IndexByte(rest, '.'); j >= 0 {
		rest = rest[:j]
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 0 || n > 65535-6000 {
		return "", 0, false
	}
	return host, n, true
}

// dialX connects to the X server d names and returns what answered.
func (e probeEnv) dialX(d string) (string, error) {
	host, num, ok := parseX(d)
	if !ok {
		return "", errUnreachable{"not an X display name"}
	}
	switch {
	case host == "" || host == "unix":
		path := filepath.Join(e.x11Dir, "X"+strconv.Itoa(num))
		if dialUnix(path, e.timeout) {
			return path, nil
		}
		// Linux X servers also listen on an abstract socket of the same name.
		if e.goos == "linux" && e.x11Dir == DefaultX11Dir {
			if dialUnix("@"+path, e.timeout) {
				return "@" + path, nil
			}
		}
		return "", errUnreachable{"no X server answers on " + path}
	case strings.HasPrefix(host, "/"):
		// A socket path given in full (launchd-style names).
		if dialUnix(d, e.timeout) {
			return d, nil
		}
		return "", errUnreachable{"no X server answers on " + d}
	default:
		addr := net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(6000+num))
		c, err := net.DialTimeout("tcp", addr, e.timeout)
		if err != nil {
			return "", errUnreachable{"no X server answers at " + addr}
		}
		_ = c.Close()
		return addr, nil
	}
}

// dialWayland connects to the Wayland socket w names: an absolute path, or a name in
// XDG_RUNTIME_DIR.
func (e probeEnv) dialWayland(w string) (string, error) {
	path := w
	if !filepath.IsAbs(w) {
		dir := e.getenv("XDG_RUNTIME_DIR")
		if dir == "" {
			return "", errUnreachable{"XDG_RUNTIME_DIR is not set"}
		}
		path = filepath.Join(dir, w)
	}
	if dialUnix(path, e.timeout) {
		return path, nil
	}
	return "", errUnreachable{"no Wayland compositor answers on " + path}
}

func dialUnix(path string, timeout time.Duration) bool {
	c, err := net.DialTimeout("unix", path, timeout)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}
