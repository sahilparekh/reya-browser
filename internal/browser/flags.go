package browser

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/testbin"
)

// DefaultWindow is the window size used when none is given.
var DefaultWindow = Size{Width: 1280, Height: 900}

// MinShmBytes is the /dev/shm size below which Chrome is told not to use it (typical of
// containers, where /dev/shm defaults to 64 MiB and renderers crash).
const MinShmBytes = 512 << 20

// Size is a width and height in pixels.
type Size struct{ Width, Height int }

// Point is a screen position in pixels.
type Point struct{ X, Y int }

// HostInfo holds the facts about the host that change the flag set.
type HostInfo struct {
	GOOS string // runtime.GOOS
	Root bool   // effective uid is 0
	// ShmBytes is the size of /dev/shm on Linux; 0 means missing or unknown. Ignored elsewhere.
	ShmBytes int64
}

// DetectHost reads the HostInfo of the running system.
func DetectHost() HostInfo {
	return HostInfo{GOOS: runtime.GOOS, Root: os.Geteuid() == 0, ShmBytes: shmSize()}
}

// FlagOptions are the inputs to BuildFlags.
type FlagOptions struct {
	// UserDataDir is the absolute profile directory. Required.
	UserDataDir string
	// Headless launches with --headless=new.
	Headless bool
	// Window is the window size. Zero means DefaultWindow.
	Window Size
	// Position is the window position (headful only). nil leaves placement to the OS.
	Position *Point
	// RealKeychain turns off the mock keychain / basic password store, so Chrome uses the OS
	// keychain (per-profile opt-out; it must stay the same for the life of a profile, or
	// stored cookies can no longer be decrypted).
	RealKeychain bool
	// ExtraArgs are user-supplied switches, validated by ValidateExtraArgs and appended last.
	ExtraArgs []string
	// AllowUnsafeArgs accepts extra switches that make the browser detectable.
	AllowUnsafeArgs bool
	// Host describes the system. Zero value: use DetectHost().
	Host HostInfo
}

// Flags is the result of BuildFlags.
type Flags struct {
	// Args is the command line after the executable, in order.
	Args []string
	// Warnings are human-readable notes (root sandbox, small /dev/shm, unsafe args).
	Warnings []string
	// Detectable lists switches in Args that a page or bot detector may notice.
	Detectable []string
}

// BuildFlags returns the base command line for a Chromium-family browser:
//
//	--remote-debugging-pipe, --user-data-dir=<dir>, --no-first-run, --no-default-browser-check,
//	--hide-crash-restore-bubble, --disable-blink-features=AutomationControlled[,<user features>],
//	--disable-features=RenderDocument,CalculateNativeWinOcclusion[,<user features>],
//	--headless=new (headless only), --window-size=W,H, --window-position=X,Y (headful, if given),
//	--use-mock-keychain (macOS) / --password-store=basic (Linux) unless RealKeychain,
//	--no-sandbox (Linux as root only), --disable-dev-shm-usage (Linux with a small /dev/shm only),
//	--no-startup-window (macOS headful),
//
// followed by the validated extra switches. Stealth and engine-specific switches are appended by
// the launcher after these.
func BuildFlags(o FlagOptions) (Flags, error) {
	if o.UserDataDir == "" || !filepath.IsAbs(o.UserDataDir) {
		return Flags{}, action.New(CodeArgInvalid,
			fmt.Sprintf("user-data-dir %q must be an absolute path", o.UserDataDir), "")
	}
	if o.Window.Width < 0 || o.Window.Height < 0 || (o.Window.Width == 0) != (o.Window.Height == 0) {
		return Flags{}, action.New(CodeArgInvalid,
			fmt.Sprintf("invalid window size %dx%d", o.Window.Width, o.Window.Height), "Give both width and height, or neither.")
	}
	host := o.Host
	if host.GOOS == "" {
		host = DetectHost()
	}
	if err := ValidateExtraArgs(o.ExtraArgs, o.AllowUnsafeArgs); err != nil {
		return Flags{}, err
	}

	// User --disable-blink-features and --disable-features values are merged into ours: Chrome
	// honours only the last occurrence of a switch, so a second flag would silently re-enable
	// automation signals or undo our feature choices.
	blink := []string{"AutomationControlled"}
	features := slices.Clone(DisabledFeatures)
	var extra []string
	for _, a := range o.ExtraArgs {
		switch name, val, _ := splitSwitch(a); name {
		case "disable-blink-features":
			blink = appendList(blink, val)
			continue
		case "disable-features":
			features = appendList(features, val)
			continue
		}
		extra = append(extra, a)
	}

	var f Flags
	add := func(args ...string) { f.Args = append(f.Args, args...) }
	add("--remote-debugging-pipe",
		"--user-data-dir="+o.UserDataDir,
		"--no-first-run",
		"--no-default-browser-check",
		"--hide-crash-restore-bubble",
		"--disable-blink-features="+strings.Join(blink, ","),
		"--disable-features="+strings.Join(features, ","))
	if o.Headless {
		add("--headless=new")
	}
	win := o.Window
	if win.Width == 0 {
		win = DefaultWindow
	}
	// The size is passed in headless mode too: headless otherwise defaults to 800x600, a
	// well-known automation size.
	add(fmt.Sprintf("--window-size=%d,%d", win.Width, win.Height))
	if !o.Headless && o.Position != nil {
		add(fmt.Sprintf("--window-position=%d,%d", o.Position.X, o.Position.Y))
	}
	if !o.RealKeychain {
		switch host.GOOS {
		case "darwin":
			add("--use-mock-keychain")
		case "linux":
			add("--password-store=basic")
		}
	}
	if host.GOOS == "linux" && host.Root {
		add("--no-sandbox")
		f.Detectable = append(f.Detectable, "--no-sandbox")
		f.Warnings = append(f.Warnings, "running as root: Chrome's sandbox needs an unprivileged user, so --no-sandbox was added")
	}
	if host.GOOS == "linux" && host.ShmBytes < MinShmBytes {
		add("--disable-dev-shm-usage")
		f.Detectable = append(f.Detectable, "--disable-dev-shm-usage")
		f.Warnings = append(f.Warnings, fmt.Sprintf("/dev/shm is %s (under %d MiB): added --disable-dev-shm-usage",
			humanBytes(host.ShmBytes), MinShmBytes>>20))
	}
	if host.GOOS == "darwin" && !o.Headless {
		add("--no-startup-window")
	}
	for _, a := range extra {
		if r, ok := LookupFlag(a); ok {
			f.Detectable = append(f.Detectable, a)
			f.Warnings = append(f.Warnings, fmt.Sprintf("unsafe argument %s accepted: %s", a, r.Reason))
		}
	}
	add(extra...)
	return f, nil
}

// DisabledFeatures are the Chrome features every launch turns off.
//
// RenderDocument: with it, a page opened in a new tab (window.open, target=_blank, a new tab
// from the debugger) commits in a fresh render frame before the browser has sent it the window
// geometry, so the first inline script can read window.outerWidth and outerHeight as 0, which
// detection scripts look for. Turning the feature off removes that race for same-site opens. A
// cross-site popup still swaps processes on commit and can occasionally read 0.
//
// CalculateNativeWinOcclusion: Chrome on Windows hides the pages of a window that another
// application's window covers, and of every window while the screen is locked. A hidden page takes
// no input (TAB_HIDDEN), so an agent could not act while a person worked in front of its browser.
// With the feature off such a page stays as it is in an uncovered window, as on the other systems,
// which do not have the feature and ignore its name. A minimized window still hides its pages.
var DisabledFeatures = []string{"RenderDocument", "CalculateNativeWinOcclusion"}

// appendList adds the comma-separated items of val to list, skipping empty items and ones
// already present.
func appendList(list []string, val string) []string {
	for _, f := range strings.Split(val, ",") {
		if f = strings.TrimSpace(f); f != "" && !slices.Contains(list, f) {
			list = append(list, f)
		}
	}
	return list
}

// mergedSwitches are the list-valued switches of which Chrome honours only the last occurrence.
var mergedSwitches = []string{"disable-features", "enable-features", "disable-blink-features", "enable-blink-features"}

// MergeListSwitches returns args with every repeated list-valued switch (--disable-features,
// --enable-features, --disable-blink-features, --enable-blink-features) collapsed into one, at
// the place of its first occurrence, its values merged in order without duplicates. Chrome
// honours only the last occurrence of a switch, so a second one would silently drop the values
// of the first.
func MergeListSwitches(args []string) []string {
	vals := map[string][]string{}
	count := map[string]int{}
	for _, a := range args {
		if name, val, ok := splitSwitch(a); ok && slices.Contains(mergedSwitches, name) {
			vals[name] = appendList(vals[name], val)
			count[name]++
		}
	}
	out := make([]string, 0, len(args))
	done := map[string]bool{}
	for _, a := range args {
		name, _, ok := splitSwitch(a)
		if !ok || !slices.Contains(mergedSwitches, name) || count[name] < 2 {
			out = append(out, a)
			continue
		}
		if done[name] {
			continue
		}
		done[name] = true
		out = append(out, "--"+name+"="+strings.Join(vals[name], ","))
	}
	return out
}

func humanBytes(n int64) string {
	if n <= 0 {
		return "missing or unreadable"
	}
	return strconv.FormatInt(n>>20, 10) + " MiB"
}

// FlagKind classifies a switch on the never-add list.
type FlagKind string

// Flag kinds.
const (
	// KindTell: a switch pages or bot detectors can observe, or that removes parts of a normal
	// browser. Refused in extra args unless AllowUnsafeArgs.
	KindTell FlagKind = "tell"
	// KindHostManaged: added automatically only when the host needs it (root, small /dev/shm).
	// Refused in extra args unless AllowUnsafeArgs.
	KindHostManaged FlagKind = "host-managed"
	// KindManaged: owned by Reya Browser (transport, profile, headless mode). Always refused in
	// extra args; use the corresponding launch option.
	KindManaged FlagKind = "managed"
	// KindTestOnly: disables TLS certificate checks. Accepted only inside `go test` binaries,
	// never in a release build, whatever AllowUnsafeArgs says.
	KindTestOnly FlagKind = "test-only"
)

// FlagRule is one entry of the never-add list.
type FlagRule struct {
	// Name is the switch name without dashes, e.g. "enable-automation".
	Name string
	// Values, when non-empty, limits the rule to switches whose comma-separated value list
	// contains one of these items (case-insensitive), e.g. disable-features=site-per-process.
	Values []string
	Kind   FlagKind
	Reason string
}

// neverAdd is the never-add list. Base flags never contain any of these switches; user extra
// args are checked against it.
var neverAdd = []FlagRule{
	{Name: "enable-automation", Kind: KindTell, Reason: "shows the automation infobar and sets navigator.webdriver"},
	{Name: "disable-popup-blocking", Kind: KindTell, Reason: "pages can test whether popups are blocked"},
	{Name: "disable-ipc-flooding-protection", Kind: KindTell, Reason: "pages can measure the missing IPC flood protection"},
	{Name: "disable-site-isolation-trials", Kind: KindTell, Reason: "changes out-of-process iframe behaviour"},
	{Name: "disable-features", Values: []string{"site-per-process", "IsolateOrigins"}, Kind: KindTell, Reason: "weakens site isolation; iframe process behaviour differs"},
	{Name: "disable-features", Values: []string{"ThirdPartyStoragePartitioning"}, Kind: KindTell, Reason: "pages can detect unpartitioned third-party storage"},
	{Name: "enable-blink-features", Values: []string{"AutomationControlled"}, Kind: KindTell, Reason: "re-enables navigator.webdriver"},
	{Name: "disable-extensions", Kind: KindTell, Reason: "removes components a normal Chrome has"},
	{Name: "disable-component-update", Kind: KindTell, Reason: "removes components a normal Chrome has"},
	{Name: "disable-default-apps", Kind: KindTell, Reason: "removes components a normal Chrome has"},
	{Name: "disable-component-extensions-with-background-pages", Kind: KindTell, Reason: "removes components a normal Chrome has"},
	{Name: "remote-debugging-port", Kind: KindTell, Reason: "opens a debugging port pages can probe from localhost; the pipe transport needs none"},
	{Name: "remote-debugging-address", Kind: KindTell, Reason: "opens a debugging port pages can probe; the pipe transport needs none"},
	{Name: "remote-allow-origins", Kind: KindTell, Reason: "lets web origins connect to the debugging port"},
	{Name: "use-gl", Values: []string{"swiftshader", "swiftshader-webgl"}, Kind: KindTell, Reason: "WebGL reports the SwiftShader software renderer, a well-known bot tell"},
	{Name: "use-angle", Values: []string{"swiftshader", "swiftshader-webgl"}, Kind: KindTell, Reason: "WebGL reports the SwiftShader software renderer, a well-known bot tell"},
	{Name: "enable-unsafe-swiftshader", Kind: KindTell, Reason: "WebGL reports the SwiftShader software renderer, a well-known bot tell"},
	{Name: "disable-gpu", Kind: KindTell, Reason: "falls back to software rendering, which pages can see in WebGL"},
	{Name: "in-process-gpu", Kind: KindTell, Reason: "changes GPU process behaviour"},
	{Name: "hide-scrollbars", Kind: KindTell, Reason: "layout values differ from a real user's"},
	{Name: "force-device-scale-factor", Kind: KindTell, Reason: "devicePixelRatio differs from the real screen"},
	{Name: "force-color-profile", Kind: KindTell, Reason: "colour values differ from a real user's"},
	{Name: "auto-open-devtools-for-tabs", Kind: KindTell, Reason: "pages can detect open DevTools"},
	{Name: "disable-background-timer-throttling", Kind: KindTell, Reason: "pages can measure background timer behaviour"},
	{Name: "disable-renderer-backgrounding", Kind: KindTell, Reason: "pages can measure background timer behaviour"},
	{Name: "disable-backgrounding-occluded-windows", Kind: KindTell, Reason: "pages can measure background timer behaviour"},
	{Name: "metrics-recording-only", Kind: KindTell, Reason: "not needed; every flag must justify itself"},
	{Name: "disable-background-networking", Kind: KindTell, Reason: "not needed; every flag must justify itself"},
	{Name: "disable-sync", Kind: KindTell, Reason: "not needed; every flag must justify itself"},
	{Name: "disable-client-side-phishing-detection", Kind: KindTell, Reason: "not needed; every flag must justify itself"},
	{Name: "disable-breakpad", Kind: KindTell, Reason: "not needed; every flag must justify itself"},
	{Name: "disable-web-security", Kind: KindTell, Reason: "turns off the same-origin policy; pages can detect it and it exposes the profile"},
	{Name: "allow-running-insecure-content", Kind: KindTell, Reason: "allows mixed content on HTTPS pages; detectable and unsafe"},
	{Name: "unsafely-treat-insecure-origin-as-secure", Kind: KindTell, Reason: "grants secure-context APIs to insecure origins; detectable and unsafe"},
	{Name: "user-agent", Kind: KindTell, Reason: "a header-only user agent disagrees with navigator and client hints; identity comes from the stealth persona"},

	{Name: "no-sandbox", Kind: KindHostManaged, Reason: "disables the sandbox; added automatically only when running as root"},
	{Name: "disable-dev-shm-usage", Kind: KindHostManaged, Reason: "changes shared-memory behaviour; added automatically only when /dev/shm is small"},

	{Name: "remote-debugging-pipe", Kind: KindManaged, Reason: "the CDP transport is managed by Reya Browser"},
	{Name: "remote-debugging-io-pipes", Kind: KindManaged, Reason: "the CDP transport is managed by Reya Browser (Windows pipe handles)"},
	{Name: "user-data-dir", Kind: KindManaged, Reason: "the profile directory is managed by Reya Browser; use a profile instead"},
	{Name: "headless", Kind: KindManaged, Reason: "use the headless launch option (only --headless=new is ever used)"},
	{Name: "no-startup-window", Kind: KindManaged, Reason: "window creation is managed by Reya Browser"},

	{Name: "ignore-certificate-errors", Kind: KindTestOnly, Reason: "disables TLS certificate checks; test builds only"},
	{Name: "ignore-certificate-errors-spki-list", Kind: KindTestOnly, Reason: "bypasses TLS certificate checks for pinned keys; test builds only"},
	{Name: "ignore-ssl-errors", Kind: KindTestOnly, Reason: "disables TLS certificate checks; test builds only"},
	{Name: "allow-insecure-localhost", Kind: KindTestOnly, Reason: "accepts invalid certificates on localhost; test builds only"},
}

// ForbiddenFlags returns a copy of the never-add list.
func ForbiddenFlags() []FlagRule {
	out := make([]FlagRule, len(neverAdd))
	for i, r := range neverAdd {
		r.Values = slices.Clone(r.Values)
		out[i] = r
	}
	return out
}

// testBuild reports whether the code runs inside a `go test` binary. Tests swap it to check the
// release behaviour.
var testBuild = testbin.Running

// splitSwitch splits "--name=value" (or "-name=value") into its parts. ok is false for an
// argument that is not a switch.
func splitSwitch(arg string) (name, value string, ok bool) {
	s, found := strings.CutPrefix(arg, "--")
	if !found {
		s, found = strings.CutPrefix(arg, "-")
	}
	if !found || s == "" || strings.HasPrefix(s, "-") {
		return "", "", false
	}
	name, value, _ = strings.Cut(s, "=")
	return name, value, true
}

// LookupFlag returns the never-add rule an argument violates, if any. Switch names and listed
// values are compared without regard to case: Chrome lower-cases switch names on Windows (so
// --No-Sandbox is --no-sandbox there) and reads them as written on macOS and Linux, where a
// switch in another case does nothing; refusing it everywhere costs nothing and leaves no way
// around the list.
func LookupFlag(arg string) (FlagRule, bool) {
	name, value, ok := splitSwitch(arg)
	if !ok {
		return FlagRule{}, false
	}
	for _, r := range neverAdd {
		if !strings.EqualFold(r.Name, name) {
			continue
		}
		if len(r.Values) == 0 {
			return r, true
		}
		for _, item := range strings.Split(value, ",") {
			item = featureName(item)
			for _, v := range r.Values {
				if strings.EqualFold(item, v) {
					return r, true
				}
			}
		}
	}
	return FlagRule{}, false
}

// featureName reduces a feature-list item to the feature name Chrome applies: it drops a leading
// "*" (default-state marker) and anything from the first "<" (field-trial suffix) or ":"
// (parameters), which Chrome strips while still applying the override.
func featureName(item string) string {
	item = strings.TrimSpace(item)
	item = strings.TrimPrefix(item, "*")
	if i := strings.IndexAny(item, "<:"); i >= 0 {
		item = item[:i]
	}
	return strings.TrimSpace(item)
}

// ValidateExtraArgs checks user-supplied launch switches. It refuses arguments that are not
// switches, switches Reya Browser manages itself, and switches on the never-add list (the last
// unless allowUnsafe). TLS-bypass switches are refused outside test binaries regardless of
// allowUnsafe.
func ValidateExtraArgs(args []string, allowUnsafe bool) error {
	var problems []string
	var hint string
	for _, a := range args {
		if _, _, ok := splitSwitch(a); !ok {
			return action.New(CodeArgInvalid, fmt.Sprintf("extra argument %q is not a switch", a),
				"Pass only --name or --name=value switches; open URLs with the open tool.")
		}
		r, bad := LookupFlag(a)
		if !bad {
			continue
		}
		switch r.Kind {
		case KindTell, KindHostManaged:
			if allowUnsafe {
				continue
			}
			hint = "Remove it: sites can detect a browser started with it."
		case KindTestOnly:
			if testBuild() {
				continue
			}
		case KindManaged:
		}
		problems = append(problems, fmt.Sprintf("%s (%s)", a, r.Reason))
	}
	if len(problems) == 0 {
		return nil
	}
	if hint == "" {
		hint = "Remove it from extra_args."
	}
	return action.New(CodeArgForbidden, "refused launch argument(s): "+strings.Join(problems, "; "), hint)
}
