package launcher

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
)

// defaultDirEnv describes the host for DefaultChromeDirs, so tests can
// resolve any OS's layout.
type defaultDirEnv struct {
	goos   string
	home   string
	getenv func(string) string
}

func hostDirEnv() defaultDirEnv {
	home, _ := os.UserHomeDir()
	return defaultDirEnv{goos: runtime.GOOS, home: home, getenv: os.Getenv}
}

// DefaultChromeDirs returns the default profile directories of the
// Chromium-family browsers installed for real use on this host: the
// directories a person's everyday browser keeps its data in.
func DefaultChromeDirs() []string { return defaultChromeDirs(hostDirEnv()) }

func defaultChromeDirs(e defaultDirEnv) []string {
	if e.home == "" {
		return nil
	}
	var names []string
	var base string
	switch e.goos {
	case "darwin":
		base = filepath.Join(e.home, "Library", "Application Support")
		names = []string{
			"Google/Chrome", "Google/Chrome Beta", "Google/Chrome Dev", "Google/Chrome Canary",
			"Google/Chrome for Testing", "Chromium", "Microsoft Edge", "Microsoft Edge Beta",
			"Microsoft Edge Dev", "Microsoft Edge Canary", "BraveSoftware/Brave-Browser", "Vivaldi",
		}
	case "linux":
		base = filepath.Join(e.home, ".config")
		if x := e.getenv("XDG_CONFIG_HOME"); x != "" && filepath.IsAbs(x) {
			base = filepath.Clean(x)
		}
		names = []string{
			"google-chrome", "google-chrome-beta", "google-chrome-unstable", "google-chrome-for-testing",
			"chromium", "microsoft-edge", "microsoft-edge-beta", "microsoft-edge-dev",
			"BraveSoftware/Brave-Browser", "vivaldi",
		}
	case "windows":
		base = filepath.Join(e.home, "AppData", "Local")
		if x := e.getenv("LOCALAPPDATA"); x != "" && filepath.IsAbs(x) {
			base = filepath.Clean(x)
		}
		names = []string{
			"Google/Chrome/User Data", "Google/Chrome Beta/User Data", "Google/Chrome Dev/User Data",
			"Google/Chrome SxS/User Data", "Google/Chrome for Testing/User Data", "Chromium/User Data",
			"Microsoft/Edge/User Data", "Microsoft/Edge Beta/User Data", "Microsoft/Edge Dev/User Data",
			"Microsoft/Edge SxS/User Data", "BraveSoftware/Brave-Browser/User Data", "Vivaldi/User Data",
		}
	default:
		return nil
	}
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = filepath.Join(base, filepath.FromSlash(n))
	}
	return out
}

// checkNotDefaultDir refuses a profile directory that is, lies inside, or
// contains a browser's default profile directory, or that is or contains the
// home directory. Chrome ignores the debugging switches for its default
// directory; a launch there would touch the person's everyday profile, and
// removing or sweeping a directory above one would destroy it.
func checkNotDefaultDir(dir string) error {
	return checkNotDefaultDirIn(hostDirEnv(), dir)
}

func checkNotDefaultDirIn(e defaultDirEnv, dir string) error {
	for _, d := range defaultChromeDirs(e) {
		if within(e.goos, dir, d) {
			return action.New(browser.CodeDefaultChromeDir,
				"refusing to use "+dir+": it is (or is inside) the browser's own default profile directory "+d,
				"Use a Reya Browser profile instead. To drive your everyday Chrome, attach to it after enabling remote debugging at chrome://inspect/#remote-debugging.")
		}
		if within(e.goos, d, dir) {
			return action.New(browser.CodeDefaultChromeDir,
				"refusing to use "+dir+": it contains the browser's own default profile directory "+d,
				"Use a dedicated directory for Reya Browser profiles, such as one under the daemon's data directory.")
		}
	}
	if e.home != "" && within(e.goos, e.home, dir) {
		return action.New(browser.CodeDefaultChromeDir,
			"refusing to use "+dir+": it is or contains the home directory "+e.home,
			"Use a dedicated directory for Reya Browser profiles, such as one under the daemon's data directory.")
	}
	return nil
}

// CheckManagedRoot refuses a directory that is too wide to manage: one that
// is not absolute, or that is, contains or lies inside a browser's default
// profile directory, or that is or contains the home directory (compared
// through symlinks, and case-insensitively on macOS and Windows). Profiles are only
// removed, and processes only swept by --user-data-dir, inside managed
// roots; other applications' helper processes carry --user-data-dir too, so
// a wide root would reach them.
func CheckManagedRoot(root string) error {
	if root == "" || !filepath.IsAbs(root) {
		return action.New(browser.CodeArgInvalid, fmt.Sprintf("managed directory %q is not an absolute path", root),
			"Use absolute paths for the data and profile directories.")
	}
	return checkNotDefaultDir(root)
}

// insideAny reports whether dir lies strictly inside one of roots, comparing
// the cleaned and the symlink-resolved spellings.
func insideAny(goos, dir string, roots []string) bool {
	for _, r := range roots {
		if r == "" || !filepath.IsAbs(r) {
			continue
		}
		if within(goos, dir, r) && !within(goos, r, dir) {
			return true
		}
	}
	return false
}

// within reports whether dir equals root or lies inside it, comparing the
// cleaned and the symlink-resolved spellings. macOS and Windows file systems
// are normally case-insensitive, so the comparison is too there.
func within(goos, dir, root string) bool {
	for _, d := range spellings(dir) {
		for _, r := range spellings(root) {
			if goos == "darwin" || goos == "windows" {
				d, r = strings.ToLower(d), strings.ToLower(r)
			}
			if d == r || strings.HasPrefix(d, strings.TrimSuffix(r, string(filepath.Separator))+string(filepath.Separator)) {
				return true
			}
		}
	}
	return false
}

func spellings(p string) []string {
	out := []string{filepath.Clean(p)}
	if r, err := filepath.EvalSymlinks(p); err == nil && r != out[0] {
		out = append(out, r)
	} else if err != nil {
		// The directory may not exist yet; resolve its nearest existing
		// parent so a symlinked parent still matches.
		parent, rest := filepath.Dir(out[0]), filepath.Base(out[0])
		for parent != filepath.Dir(parent) {
			if r, err := filepath.EvalSymlinks(parent); err == nil {
				if j := filepath.Join(r, rest); j != out[0] {
					out = append(out, j)
				}
				break
			}
			rest = filepath.Join(filepath.Base(parent), rest)
			parent = filepath.Dir(parent)
		}
	}
	return out
}
