package selfupdate

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
)

// Method is how the running binary was installed, which decides who may replace it.
type Method string

const (
	// MethodRelease is a release binary placed by install.sh or by hand: `update` replaces it.
	MethodRelease  Method = "release"
	MethodHomebrew Method = "homebrew"
	MethodNPM      Method = "npm"
	MethodPip      Method = "pip"
	MethodPipx     Method = "pipx"
	MethodGo       Method = "go-install"
	MethodNix      Method = "nix"
	MethodSnap     Method = "snap"
	MethodMise     Method = "mise"
	MethodAsdf     Method = "asdf"
	MethodAqua     Method = "aqua"
	MethodScoop    Method = "scoop"
	MethodWinget   Method = "winget"
	MethodChoco    Method = "chocolatey"
	// MethodContainer is a binary inside a container image: update the image instead.
	MethodContainer Method = "container"
	// MethodDev is a development build (version "dev"), which has no release to compare with.
	MethodDev Method = "dev"
)

// ModulePath is the Go module of the program.
const ModulePath = "github.com/sahilparekh/reya-browser"

// Install describes the running binary.
type Install struct {
	Method Method `json:"method"`
	// Path is the binary's resolved path (symlinks followed).
	Path string `json:"path"`
	// Command is what upgrades a package-manager install; empty for the others.
	Command string `json:"command,omitempty"`
	// Reason says why `update` does not replace the binary: a container, a development build,
	// or a manager without a single upgrade command.
	Reason string `json:"reason,omitempty"`
}

// Managed reports whether something other than `update` owns the binary.
func (i Install) Managed() bool { return i.Method != MethodRelease }

// Probe is what Detect reads from the system; DefaultProbe fills it for this process.
type Probe struct {
	// Path is the binary's path with symlinks resolved.
	Path string
	// Version is the version the build carries ("dev" when it was not set by a release build).
	Version string
	// ModuleVersion is the main module's version from the build info: a tag such as v0.1.0 for
	// `go install …@version`, "(devel)" or empty for a local build.
	ModuleVersion string
	// VCS is true when the build info records a version control checkout (vcs.revision): a
	// build in a clone, which `go install module@version` never is.
	VCS    bool
	Getenv func(string) string
	// Exists reports whether a file exists (container markers).
	Exists func(string) bool
	Home   string
}

// DefaultProbe describes this process.
func DefaultProbe(version string) Probe {
	p := Probe{Version: version, Getenv: os.Getenv, Exists: func(name string) bool {
		_, err := os.Stat(name)
		return err == nil
	}}
	if exe, err := os.Executable(); err == nil {
		if r, err := filepath.EvalSymlinks(exe); err == nil {
			exe = r
		}
		p.Path = exe
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		p.ModuleVersion = bi.Main.Version
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" {
				p.VCS = true
			}
		}
	}
	p.Home, _ = os.UserHomeDir()
	return p
}

// Detect tells how the binary at p.Path was installed, from its path and build information.
func Detect(p Probe) Install {
	in := Install{Method: MethodRelease, Path: p.Path}
	getenv := p.Getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	exists := p.Exists
	if exists == nil {
		exists = func(string) bool { return false }
	}
	slash := filepath.ToSlash(p.Path)
	has := func(sub string) bool { return strings.Contains(slash, sub) }
	under := func(dir string) bool {
		if dir == "" || !filepath.IsAbs(dir) {
			return false
		}
		return strings.HasPrefix(filepath.Clean(p.Path), filepath.Clean(dir)+string(filepath.Separator))
	}
	// Windows paths are matched case-insensitively with forward slashes, and only when the path
	// is one (a drive letter or a UNC share), so no Unix path can take these branches.
	win := strings.ToLower(strings.ReplaceAll(p.Path, `\`, "/"))
	isWin := len(win) > 2 && (win[1] == ':' && win[2] == '/' || strings.HasPrefix(win, "//"))
	winHas := func(sub string) bool { return isWin && strings.Contains(win, sub) }
	switch {
	case winHas("/scoop/apps/") || winHas("/scoop/shims/"):
		in.Method, in.Command = MethodScoop, "scoop update reya-browser"
	case winHas("/microsoft/winget/packages/") || winHas("/microsoft/winget/links/"):
		in.Method, in.Command = MethodWinget, "winget upgrade "+wingetID(p.Path)
	case winHas("/chocolatey/"):
		in.Method, in.Command = MethodChoco, "choco upgrade reya-browser"
	case exists("/.dockerenv") || exists("/run/.containerenv") || getenv("container") != "":
		in.Method = MethodContainer
		in.Reason = "this binary runs in a container: pull or build a newer image instead (an update inside the container would be lost when it is recreated)"
	// Only the layouts the managers create count, not their names anywhere in a path: a
	// user called pipx or a checkout called homebrew holds plain installs.
	case has("/Cellar/") || has("/Caskroom/") || strings.HasPrefix(slash, "/opt/homebrew/") || has("/.linuxbrew/"):
		in.Method, in.Command = MethodHomebrew, "brew upgrade reya-browser"
	case strings.HasPrefix(slash, "/nix/store/"):
		in.Method = MethodNix
		in.Reason = managedBy("Nix", p.Path, "update the package in your Nix configuration or profile")
	case strings.HasPrefix(slash, "/snap/"):
		in.Method, in.Command = MethodSnap, "snap refresh reya-browser"
	case has("/mise/installs/"):
		in.Method = MethodMise
		in.Reason = managedBy("mise", p.Path, "install the new version with mise and select it")
	case has("/.asdf/installs/") || under(filepath.Join(getenv("ASDF_DATA_DIR"), "installs")):
		in.Method = MethodAsdf
		in.Reason = managedBy("asdf", p.Path, "install the new version with asdf and select it")
	case has("/aquaproj-aqua/pkgs/") || has("/aqua/pkgs/") || under(filepath.Join(getenv("AQUA_ROOT_DIR"), "pkgs")):
		in.Method = MethodAqua
		in.Reason = managedBy("aqua", p.Path, "change the version in your aqua configuration")
	case has("/node_modules/"):
		in.Method, in.Command = MethodNPM, "npm install -g reya-browser@latest"
	case has("/pipx/venvs/"):
		in.Method, in.Command = MethodPipx, "pipx upgrade reya-browser"
	case has("/site-packages/") || has("/dist-packages/"):
		in.Method, in.Command = MethodPip, "pip install --upgrade reya-browser"
	case p.Version == "dev" && strings.HasPrefix(p.ModuleVersion, "v") && !p.VCS:
		// `go install …@version` stamps the module version but not main.version; a build in a
		// clone gets a version from the checkout too, but also records the checkout.
		in.Method = MethodGo
	case p.Version == "dev":
		in.Method = MethodDev
		in.Reason = "this is a development build (version \"dev\"), not a release: rebuild it from source, or install a release with install.sh"
	case goBin(getenv, p.Home) != "" && under(goBin(getenv, p.Home)):
		in.Method = MethodGo
	}
	if in.Method == MethodGo {
		in.Command = "go install " + ModulePath + "/cmd/reya-browser@latest"
	}
	return in
}

// wingetID reads the package id from a winget install path
// (...\WinGet\Packages\<Id>_<source>\reya-browser.exe): "--id <Id>", or the program name when
// the path does not say.
func wingetID(p string) string {
	parts := strings.Split(strings.ReplaceAll(p, `\`, "/"), "/")
	for i, part := range parts {
		if strings.EqualFold(part, "Packages") && i+2 < len(parts) && i > 0 && strings.EqualFold(parts[i-1], "WinGet") {
			if id, _, ok := strings.Cut(parts[i+1], "_"); ok && id != "" && !strings.ContainsAny(id, " \"&|<>^%") {
				return "--id " + id
			}
		}
	}
	return "reya-browser"
}

// managedBy explains that a tool owns the binary.
func managedBy(tool, path, how string) string {
	return "reya-browser is managed by " + tool + " (" + path + "): update it there (" + how + "); update changes nothing"
}

// goBin is where `go install` puts binaries: GOBIN, else the first GOPATH entry's bin, else
// ~/go/bin.
func goBin(getenv func(string) string, home string) string {
	if b := getenv("GOBIN"); b != "" {
		return b
	}
	if gp := getenv("GOPATH"); gp != "" {
		return filepath.Join(filepath.SplitList(gp)[0], "bin")
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, "go", "bin")
}
