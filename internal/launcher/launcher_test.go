package launcher

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/launcher/fakebrowser"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/proc"
)

func TestMain(m *testing.M) {
	fakebrowser.RunIfRequested()
	os.Exit(m.Run())
}

// fakeOptions returns launch options for a fake browser with an ephemeral
// profile under a temp root.
func fakeOptions(t *testing.T, cfg fakebrowser.Config) Options {
	t.Helper()
	return Options{
		Path:          fakebrowser.Path(t),
		Session:       "test",
		EphemeralRoot: filepath.Join(t.TempDir(), "tmp"),
		Headless:      true,
		Env:           fakebrowser.Env(cfg),
		StartTimeout:  10 * time.Second,
	}
}

func launchFake(t *testing.T, o Options) *Browser {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	b, err := Launch(ctx, o)
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	t.Cleanup(func() { _, _ = b.Close(context.Background(), CloseOptions{Kill: true}) })
	return b
}

func waitClosed(t *testing.T, ch <-chan struct{}, d time.Duration, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(d):
		t.Fatalf("%s did not happen within %s", what, d)
	}
}

func alive(pid int) bool {
	p, err := proc.Info(pid)
	return err == nil && !p.Zombie
}

func TestLaunchHandshakeAndGracefulClose(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args.json")
	o := fakeOptions(t, fakebrowser.Config{ArgsFile: argsFile})
	o.Env = append(o.Env, "REYA_TEST_SECRET=s3cr3t-value")
	b := launchFake(t, o)

	if b.Version().Product != fakebrowser.Product {
		t.Errorf("product = %q, want %q", b.Version().Product, fakebrowser.Product)
	}
	if !b.Ephemeral() || !strings.HasPrefix(filepath.Base(b.UserDataDir()), "udd-test-") {
		t.Errorf("profile %q is not an ephemeral udd-test-* directory", b.UserDataDir())
	}
	if m := permtest.Perm(t, b.UserDataDir()); m != 0o700 {
		t.Errorf("profile dir mode %v", m)
	}

	a, err := fakebrowser.ReadArgs(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--remote-debugging-pipe", "--user-data-dir=" + b.UserDataDir(), "--headless=new"} {
		if !slices.Contains(a.Args, want) {
			t.Errorf("argv lacks %s: %v", want, a.Args)
		}
	}
	for _, arg := range a.Args[1:] {
		if r, bad := browser.LookupFlag(arg); bad && r.Kind != browser.KindManaged {
			t.Errorf("argv carries never-add switch %s", arg)
		}
		if strings.Contains(arg, "s3cr3t") {
			t.Errorf("a secret from Env reached argv: %s", arg)
		}
	}
	if !slices.Contains(a.Env, "REYA_TEST_SECRET=s3cr3t-value") {
		t.Error("extra env entry did not reach the browser's environment")
	}

	rep, err := b.Close(context.Background(), CloseOptions{})
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if rep.EndedBy != proc.EndedByBrowser || !rep.Exit.Requested || rep.Exit.Code != 0 {
		t.Errorf("report = %+v, want ended by the browser after a requested close", rep)
	}
	if !rep.ConfirmedGone || !rep.RemovedUserDataDir {
		t.Errorf("report = %+v, want confirmed gone and the profile removed", rep)
	}
	if _, err := os.Stat(b.UserDataDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ephemeral profile still exists: %v", err)
	}
	again, err2 := b.Close(context.Background(), CloseOptions{})
	if err2 != nil || again.PID != rep.PID || again.EndedBy != rep.EndedBy {
		t.Errorf("second Close = %+v, %v; want the first report", again, err2)
	}
}

func TestStartFailureMissingLibraries(t *testing.T) {
	code := 127
	o := fakeOptions(t, fakebrowser.Config{
		ExitCode: &code,
		Stderr:   "chrome: error while loading shared libraries: libnss3.so: cannot open shared object file: No such file or directory\n",
	})
	_, err := Launch(context.Background(), o)
	if action.CodeOf(err) != browser.CodeLaunchFailed {
		t.Fatalf("err = %v, want %s", err, browser.CodeLaunchFailed)
	}
	var ae *action.Error
	errors.As(err, &ae)
	if !strings.Contains(ae.Hint, "libnss3") || !strings.Contains(ae.Message, "libnss3.so") {
		t.Errorf("error does not name the library and package: %+v", ae)
	}
	if !strings.Contains(ae.Message, "exit status 127") {
		t.Errorf("message lacks the exit status: %q", ae.Message)
	}
	assertNoProfilesLeft(t, o.EphemeralRoot)
}

func TestStartTimeoutKillsTheProcess(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args.json")
	o := fakeOptions(t, fakebrowser.Config{Silent: true, ArgsFile: argsFile, Stderr: "still starting\n"})
	o.StartTimeout = 300 * time.Millisecond
	start := time.Now()
	_, err := Launch(context.Background(), o)
	if action.CodeOf(err) != browser.CodeLaunchTimeout {
		t.Fatalf("err = %v, want %s", err, browser.CodeLaunchTimeout)
	}
	if !strings.Contains(err.Error(), "still starting") {
		t.Errorf("timeout error lacks the browser's last output: %v", err)
	}
	if d := time.Since(start); d > 8*time.Second {
		t.Errorf("Launch took %s to give up", d)
	}
	assertNoProfilesLeft(t, o.EphemeralRoot)
}

// A request whose deadline ends is not reported as a browser that did not answer: no browser
// is started for a request that has already ended, and one cut short says how long it had.
func TestCallerDeadlineIsNotABrowserTimeout(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args.json")
	o := fakeOptions(t, fakebrowser.Config{ArgsFile: argsFile})
	ended, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, err := Launch(ended, o)
	if action.CodeOf(err) != browser.CodeLaunchTimeout || !strings.Contains(err.Error(), "before the browser was started") {
		t.Errorf("ended request: err = %v", err)
	}
	if _, serr := os.Stat(argsFile); serr == nil {
		t.Error("a browser was started for a request that had already ended")
	}
	assertNoProfilesLeft(t, o.EphemeralRoot)

	o = fakeOptions(t, fakebrowser.Config{Silent: true})
	short, cancel2 := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel2()
	_, err = Launch(short, o)
	if action.CodeOf(err) != browser.CodeLaunchTimeout || !strings.Contains(err.Error(), "the request's deadline ended") ||
		strings.Contains(err.Error(), "did not answer") {
		t.Errorf("request cut short: err = %v", err)
	}
	assertNoProfilesLeft(t, o.EphemeralRoot)
}

func TestDefaultChromeDirRefusedBeforeStart(t *testing.T) {
	dirs := DefaultChromeDirs()
	if len(dirs) == 0 {
		t.Skip("no default directories on this OS")
	}
	o := fakeOptions(t, fakebrowser.Config{})
	// Only the path is checked; nothing is created or started.
	o.UserDataDir = dirs[0]
	_, err := Launch(context.Background(), o)
	if action.CodeOf(err) != browser.CodeDefaultChromeDir {
		t.Fatalf("err = %v, want %s", err, browser.CodeDefaultChromeDir)
	}
}

func TestDefaultChromeDirTable(t *testing.T) {
	home := t.TempDir()
	env := func(goos string, vars map[string]string) defaultDirEnv {
		return defaultDirEnv{goos: goos, home: home, getenv: func(k string) string { return vars[k] }}
	}
	cases := []struct {
		name string
		env  defaultDirEnv
		dir  string
		want bool
	}{
		{"mac chrome", env("darwin", nil), home + "/Library/Application Support/Google/Chrome", true},
		{"mac chrome trailing slash", env("darwin", nil), home + "/Library/Application Support/Google/Chrome/", true},
		{"mac chrome other case", env("darwin", nil), home + "/library/application support/google/chrome", true},
		{"mac inside chrome", env("darwin", nil), home + "/Library/Application Support/Google/Chrome/Profile 1", true},
		{"mac chromium", env("darwin", nil), home + "/Library/Application Support/Chromium", true},
		{"mac sibling", env("darwin", nil), home + "/Library/Application Support/Google/Chrome2", false},
		{"mac ours", env("darwin", nil), home + "/Library/Application Support/reya-browser/profiles/work", false},
		{"linux chrome", env("linux", nil), home + "/.config/google-chrome", true},
		{"linux xdg", env("linux", map[string]string{"XDG_CONFIG_HOME": home + "/xdg"}), home + "/xdg/chromium", true},
		{"linux case matters", env("linux", nil), home + "/.config/Google-Chrome", false},
		{"linux ours", env("linux", nil), home + "/.local/share/reya-browser/tmp/udd-x", false},
		{"windows chrome", env("windows", nil), filepath.Join(home, "AppData", "Local", "Google", "Chrome", "User Data"), true},
		{"windows edge other case", env("windows", nil), filepath.Join(home, "appdata", "local", "microsoft", "edge", "user data", "Default"), true},
		{"windows localappdata", env("windows", map[string]string{"LOCALAPPDATA": filepath.Join(home, "lad")}), filepath.Join(home, "lad", "Chromium", "User Data"), true},
		{"windows ours", env("windows", nil), filepath.Join(home, "AppData", "Local", "reya-browser", "profiles", "work"), false},
	}
	for _, c := range cases {
		err := checkNotDefaultDirIn(c.env, c.dir)
		if got := action.CodeOf(err) == browser.CodeDefaultChromeDir; got != c.want {
			t.Errorf("%s: refused = %v, want %v (%v)", c.name, got, c.want, err)
		}
	}

	// A symlink to the default directory is refused too.
	def := filepath.Join(home, ".config", "google-chrome")
	if err := os.MkdirAll(def, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "link")
	permtest.Symlink(t, def, link)
	if err := checkNotDefaultDirIn(env("linux", nil), link); action.CodeOf(err) != browser.CodeDefaultChromeDir {
		t.Errorf("symlinked default dir not refused: %v", err)
	}
	if err := checkNotDefaultDirIn(env("linux", nil), filepath.Join(link, "Default")); action.CodeOf(err) != browser.CodeDefaultChromeDir {
		t.Errorf("dir inside a symlinked default dir not refused: %v", err)
	}
}

func TestForbiddenExtraArgRefusedBeforeStart(t *testing.T) {
	o := fakeOptions(t, fakebrowser.Config{})
	o.ExtraArgs = []string{"--enable-automation"}
	_, err := Launch(context.Background(), o)
	if action.CodeOf(err) != browser.CodeArgForbidden {
		t.Fatalf("err = %v, want %s", err, browser.CodeArgForbidden)
	}
	assertNoProfilesLeft(t, o.EphemeralRoot)
}

func TestGracefulCloseEscalatesToSIGKILL(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no SIGTERM a process can ignore; both signals terminate")
	}
	o := fakeOptions(t, fakebrowser.Config{IgnoreTERM: true, IgnoreClose: true})
	b := launchFake(t, o)
	start := time.Now()
	rep, err := b.Close(context.Background(), CloseOptions{
		GraceTimeout: 200 * time.Millisecond, TermTimeout: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if rep.EndedBy != proc.EndedBySIGKILL || rep.Exit.Signal != syscall.SIGKILL.String() {
		t.Errorf("report = %+v, want ended by SIGKILL", rep)
	}
	if !rep.ConfirmedGone {
		t.Errorf("not confirmed gone: %+v", rep)
	}
	if d := time.Since(start); d > 6*time.Second {
		t.Errorf("Close took %s", d)
	}
}

func TestForceCloseUsesSIGTERM(t *testing.T) {
	b := launchFake(t, fakeOptions(t, fakebrowser.Config{}))
	rep, err := b.Close(context.Background(), CloseOptions{Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.EndedBy != proc.EndedBySIGTERM {
		t.Errorf("ended by %q, want SIGTERM", rep.EndedBy)
	}
}

func TestKillEndsTheProcessGroupAndSweeps(t *testing.T) {
	o := fakeOptions(t, fakebrowser.Config{Children: 2, ChildIgnoreTERM: true})
	b := launchFake(t, o)
	children := waitChildren(t, b, 2)
	rep, err := b.Close(context.Background(), CloseOptions{Kill: true})
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if rep.EndedBy != proc.EndedBySIGKILL || !rep.ConfirmedGone || rep.Sweep == nil {
		t.Errorf("report = %+v", rep)
	}
	for _, pid := range children {
		if alive(pid) {
			t.Errorf("helper %d survived", pid)
		}
	}
}

// waitChildren waits until the fake's helpers are listed and returns their
// pids.
func waitChildren(t *testing.T, b *Browser, n int) []int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		procs, err := proc.List()
		if err != nil {
			t.Fatal(err)
		}
		var pids []int
		for _, p := range proc.Descendants(procs, b.PID()) {
			if !p.Zombie {
				pids = append(pids, p.PID)
			}
		}
		if len(pids) >= n {
			return pids
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d helpers appeared", len(pids), n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestExternalKillIsObserved(t *testing.T) {
	b := launchFake(t, fakeOptions(t, fakebrowser.Config{}))
	if err := killPID(b.PID()); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, b.Done(), 2*time.Second, "exit detection")
	e, ok := b.Exit()
	wantSignal, wantCode := syscall.SIGKILL.String(), -1
	if runtime.GOOS == "windows" {
		wantSignal, wantCode = "", 1 // TerminateProcess(1): no signal, an exit code
	}
	if !ok || e.Signal != wantSignal || e.Requested || e.Code != wantCode {
		t.Errorf("exit = %+v, %v; want an unrequested SIGKILL", e, ok)
	}
	waitClosed(t, b.Conn().Done(), 2*time.Second, "connection end")
	rep, err := b.Close(context.Background(), CloseOptions{})
	if err != nil || !rep.AlreadyExited || !rep.RemovedUserDataDir {
		t.Errorf("Close after exit = %+v, %v", rep, err)
	}
}

func TestKeepUserDataDirAndRelaunch(t *testing.T) {
	o := fakeOptions(t, fakebrowser.Config{})
	b := launchFake(t, o)
	if _, err := b.Close(context.Background(), CloseOptions{KeepUserDataDir: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(b.UserDataDir()); err != nil {
		t.Fatalf("kept profile is gone: %v", err)
	}
	b2 := launchFake(t, b.Options())
	if b2.UserDataDir() != b.UserDataDir() || !b2.RemovesUserDataDir() || b2.Ephemeral() {
		t.Errorf("relaunch profile = %q (removes=%v, ephemeral=%v)", b2.UserDataDir(), b2.RemovesUserDataDir(), b2.Ephemeral())
	}
	rep, err := b2.Close(context.Background(), CloseOptions{})
	if err != nil || !rep.RemovedUserDataDir {
		t.Errorf("Close = %+v, %v", rep, err)
	}
}

func TestConnOptionsReachTheConnection(t *testing.T) {
	o := fakeOptions(t, fakebrowser.Config{})
	audit := cdp.NewAuditLog(0)
	o.CDP = cdp.Options{Audit: audit}
	b := launchFake(t, o)
	if b.Conn().Audit() != audit {
		t.Fatal("the connection does not use the given audit log")
	}
	if audit.Sent("Browser.getVersion") != 1 {
		t.Errorf("handshake not audited: %+v", audit.Counts())
	}
}

func TestHeadfulLinuxNeedsADisplay(t *testing.T) {
	if err := checkDisplay("linux", false, []string{"PATH=/bin"}); action.CodeOf(err) != browser.CodeDisplayUnavailable {
		t.Errorf("no display: %v", err)
	}
	if err := checkDisplay("linux", false, []string{"DISPLAY=:0", "DISPLAY="}); action.CodeOf(err) != browser.CodeDisplayUnavailable {
		t.Errorf("display overridden to empty: %v", err)
	}
	for _, env := range [][]string{{"DISPLAY=:1"}, {"WAYLAND_DISPLAY=wayland-0"}} {
		if err := checkDisplay("linux", false, env); err != nil {
			t.Errorf("%v: %v", env, err)
		}
	}
	if err := checkDisplay("linux", true, nil); err != nil {
		t.Errorf("headless: %v", err)
	}
	if err := checkDisplay("darwin", false, nil); err != nil {
		t.Errorf("macOS: %v", err)
	}
}

func TestClassifyStartFailure(t *testing.T) {
	exit := Exit{Code: 1}
	cases := []struct {
		tail     string
		code     action.Code
		inHint   string
		inMesage string
	}{
		{"error while loading shared libraries: libgbm.so.1: cannot open\nerror while loading shared libraries: libasound.so.2: x", browser.CodeLaunchFailed, "libgbm1 libasound2", "libgbm.so.1, libasound.so.2"},
		{"[0101/000000.0:ERROR:zygote_host_impl_linux.cc(100)] Running as root without --no-sandbox is not supported.", browser.CodeLaunchFailed, "normal user", "root"},
		{"FATAL: No usable sandbox! Update your kernel", browser.CodeLaunchFailed, "AppArmor", "sandbox"},
		{"[ERROR:ozone_platform_x11.cc] Missing X server or $DISPLAY", browser.CodeDisplayUnavailable, "headless", "display"},
		{"The profile appears to be in use by another Chromium process", browser.CodeLaunchFailed, "other browser", "in use"},
		{"something odd\nlast words here\n", browser.CodeLaunchFailed, "Retry", "last words here"},
	}
	for _, c := range cases {
		err := classifyStartFailure(c.tail, exit, true)
		var ae *action.Error
		if !errors.As(err, &ae) || ae.Code != c.code || !strings.Contains(ae.Hint, c.inHint) || !strings.Contains(ae.Message, c.inMesage) {
			t.Errorf("tail %q: got %+v", c.tail, err)
		}
	}
}

func TestTailBufferKeepsTheEnd(t *testing.T) {
	tb := newTailBuffer(8)
	_, _ = tb.Write([]byte("abcdef"))
	_, _ = tb.Write([]byte("ghij"))
	if got := string(tb.bytes()); got != "cdefghij" {
		t.Errorf("tail = %q", got)
	}
	_, _ = tb.Write([]byte("0123456789"))
	if got := string(tb.bytes()); got != "23456789" {
		t.Errorf("tail = %q", got)
	}
	tb2 := newTailBuffer(1024)
	_, _ = tb2.Write([]byte("first\nsecond line\n\n"))
	if got := tb2.lastLine(); got != "second line" {
		t.Errorf("lastLine = %q", got)
	}
}

func TestEphemeralNeedsARoot(t *testing.T) {
	o := fakeOptions(t, fakebrowser.Config{})
	o.EphemeralRoot = "relative/dir"
	if _, err := Launch(context.Background(), o); action.CodeOf(err) != browser.CodeArgInvalid {
		t.Errorf("err = %v", err)
	}
	o.EphemeralRoot = ""
	o.UserDataDir = "relative"
	if _, err := Launch(context.Background(), o); action.CodeOf(err) != browser.CodeArgInvalid {
		t.Errorf("err = %v", err)
	}
	if got := safeName("../a b/c"); got != "a_b_c" {
		t.Errorf("safeName = %q", got)
	}
}

func assertNoProfilesLeft(t *testing.T, root string) {
	t.Helper()
	ents, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(ents) > 0 {
		t.Errorf("profiles left in %s: %v", root, ents)
	}
}

func TestManagedRootsMustNotBeTooWide(t *testing.T) {
	home := t.TempDir()
	setFakeHome(t, home)
	link := filepath.Join(t.TempDir(), "to-home")
	permtest.Symlink(t, home, link)
	def := DefaultChromeDirs()
	for _, c := range []struct {
		root string
		ok   bool
	}{
		{"relative/dir", false},
		{"/", false},
		{home, false},
		{filepath.Dir(home), false},
		{link, false},
		{filepath.Join(home, "reya", "profiles"), true},
		{filepath.Join(t.TempDir(), "profiles"), true},
	} {
		if err := CheckManagedRoot(c.root); (err == nil) != c.ok {
			t.Errorf("CheckManagedRoot(%s) = %v, want ok=%v", c.root, err, c.ok)
		}
	}
	if len(def) > 0 {
		for _, r := range []string{def[0], filepath.Dir(def[0]), filepath.Join(def[0], "Default")} {
			if CheckManagedRoot(r) == nil {
				t.Errorf("CheckManagedRoot(%s) accepted a default browser directory, its parent or its child", r)
			}
		}
	}
	o := fakeOptions(t, fakebrowser.Config{})
	o.ManagedRoots = []string{home}
	if _, err := Launch(context.Background(), o); action.CodeOf(err) != browser.CodeDefaultChromeDir {
		t.Errorf("Launch with the home directory as a managed root = %v", err)
	}
}

func TestProfileOutsideManagedRootsIsNeverConfirmedOrRemoved(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "outside")
	o := fakeOptions(t, fakebrowser.Config{})
	o.UserDataDir = dir
	b := launchFake(t, o)
	rep, err := b.Close(context.Background(), CloseOptions{})
	if rep.ConfirmedGone || rep.SweepSkipped == "" || action.CodeOf(err) != CodeCloseIncomplete {
		t.Errorf("Close = %+v, %v; a skipped sweep confirms nothing", rep, err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("the profile was removed: %v", err)
	}
	if gone, err := b.RemoveProfile(); gone || err == nil {
		t.Errorf("RemoveProfile = %v, %v; want a refusal", gone, err)
	}
}

func TestRemoveProfileAfterKeepingIt(t *testing.T) {
	b := launchFake(t, fakeOptions(t, fakebrowser.Config{}))
	if gone, err := b.RemoveProfile(); gone || err == nil {
		t.Errorf("RemoveProfile before Close = %v, %v", gone, err)
	}
	rep, err := b.Close(context.Background(), CloseOptions{KeepUserDataDir: true})
	if err != nil || rep.RemovedUserDataDir {
		t.Fatalf("Close = %+v, %v", rep, err)
	}
	if _, err := os.Stat(b.UserDataDir()); err != nil {
		t.Fatalf("the kept profile is gone: %v", err)
	}
	if gone, err := b.RemoveProfile(); !gone || err != nil {
		t.Errorf("RemoveProfile = %v, %v", gone, err)
	}
	if _, err := os.Stat(b.UserDataDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the profile is still there: %v", err)
	}
	if again, _ := b.Close(context.Background(), CloseOptions{}); !again.RemovedUserDataDir {
		t.Error("the report does not record the removal")
	}
}

// InUse marks the executable in use from just before the start until the browser has exited,
// is released at once when the browser does not start, and refuses the launch on error.
func TestLaunchInUseHeldUntilExit(t *testing.T) {
	var held, released atomic.Int32
	var got atomic.Value
	inUse := func(path string) (func(), error) {
		got.Store(path)
		held.Add(1)
		return func() { released.Add(1) }, nil
	}
	o := fakeOptions(t, fakebrowser.Config{})
	o.InUse = inUse
	b := launchFake(t, o)
	if held.Load() != 1 || released.Load() != 0 || got.Load() != o.Path {
		t.Fatalf("while running: held %d released %d path %v", held.Load(), released.Load(), got.Load())
	}
	if _, err := b.Close(context.Background(), CloseOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for released.Load() != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if released.Load() != 1 {
		t.Fatalf("released %d times after exit", released.Load())
	}

	code := 1
	o = fakeOptions(t, fakebrowser.Config{ExitCode: &code})
	o.InUse = inUse
	if _, err := Launch(context.Background(), o); err == nil {
		t.Fatal("a failing browser launched")
	}
	for released.Load() != 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if released.Load() != 2 {
		t.Errorf("a failed start released %d times in all", released.Load())
	}

	o = fakeOptions(t, fakebrowser.Config{})
	o.InUse = func(string) (func(), error) { return nil, errors.New("the build is being removed") }
	if _, err := Launch(context.Background(), o); action.CodeOf(err) != browser.CodeLaunchFailed || !strings.Contains(err.Error(), "being removed") {
		t.Errorf("err = %v", err)
	}
	assertNoProfilesLeft(t, o.EphemeralRoot)
}

// A launch on a virtual display takes the inherited display variables out and adds its own: the
// browser sees only those.
func TestLaunchUnsetEnv(t *testing.T) {
	t.Setenv("WAYLAND_DISPLAY", "wayland-0")
	t.Setenv("DISPLAY", ":0")
	argsFile := filepath.Join(t.TempDir(), "args.json")
	o := fakeOptions(t, fakebrowser.Config{ArgsFile: argsFile})
	o.UnsetEnv = []string{"WAYLAND_DISPLAY", "DISPLAY"}
	o.Env = append(o.Env, "DISPLAY=:42")
	b := launchFake(t, o)
	a, err := fakebrowser.ReadArgs(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	var displays []string
	for _, kv := range a.Env {
		if strings.HasPrefix(kv, "WAYLAND_DISPLAY=") || strings.HasPrefix(kv, "DISPLAY=") {
			displays = append(displays, kv)
		}
	}
	if !slices.Equal(displays, []string{"DISPLAY=:42"}) {
		t.Errorf("display variables %v", displays)
	}
	if got := b.Options().UnsetEnv; !slices.Equal(got, o.UnsetEnv) {
		t.Errorf("a relaunch would unset %v", got)
	}
}

// killPID ends pid at once: SIGKILL on Unix, TerminateProcess on Windows.
func killPID(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
