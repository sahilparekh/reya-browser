package launcher

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/launcher/fakebrowser"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

// fakeHome points the default-profile lookup at a fake home directory that
// holds a "real" Chrome profile, and returns the profile's sentinel file.
func fakeHome(t *testing.T) (home, sentinel string) {
	t.Helper()
	home = t.TempDir()
	setFakeHome(t, home)
	dirs := defaultChromeDirs(hostDirEnv())
	if len(dirs) == 0 {
		t.Skip("no default browser directories on this OS")
	}
	def := filepath.Join(dirs[0], "Default")
	if err := os.MkdirAll(def, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel = filepath.Join(def, "Cookies")
	if err := os.WriteFile(sentinel, []byte("the person's cookies"), 0o600); err != nil {
		t.Fatal(err)
	}
	return home, sentinel
}

// A profile directory that *contains* the person's default Chrome profile
// (an ancestor such as ~/Library/Application Support or ~/.config) is
// refused, so Close can never delete it with the person's Chrome profile
// inside.
func TestReviewAncestorOfDefaultProfileIsRefused(t *testing.T) {
	home, sentinel := fakeHome(t)
	ancestor := filepath.Join(home, ".config")
	switch runtime.GOOS {
	case "darwin":
		ancestor = filepath.Join(home, "Library", "Application Support")
	case "windows":
		ancestor = filepath.Join(home, "AppData", "Local")
	}
	o := fakeOptions(t, fakebrowser.Config{})
	o.UserDataDir, o.RemoveUserDataDir = ancestor, true
	b, err := Launch(context.Background(), o)
	if err == nil {
		rep, _ := b.Close(context.Background(), CloseOptions{})
		if _, serr := os.Stat(sentinel); serr != nil {
			t.Errorf("Close removed %s, which holds the person's Chrome profile (report %+v)", ancestor, rep)
		}
	}
	if action.CodeOf(err) != browser.CodeDefaultChromeDir {
		t.Errorf("launching with an ancestor of the default Chrome profile was not refused: err = %v", err)
	}
}

// RemoveUserDataDir must never delete a directory outside every managed
// root. Launch refuses the option for such a directory; if a launch were
// accepted, Close must still leave the directory alone (the leftover sweep
// is skipped there, so nothing is confirmed gone).
func TestReviewRemoveUserDataDirOutsideManagedRootsIsRefused(t *testing.T) {
	foreign := filepath.Join(t.TempDir(), "not-ours")
	if err := os.MkdirAll(foreign, 0o700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(foreign, "keep.txt")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := fakeOptions(t, fakebrowser.Config{})
	o.UserDataDir, o.RemoveUserDataDir = foreign, true
	b, lerr := Launch(context.Background(), o)
	if lerr != nil {
		if action.CodeOf(lerr) != browser.CodeArgInvalid {
			t.Errorf("Launch refused with %v, want %s", lerr, browser.CodeArgInvalid)
		}
	} else {
		rep, err := b.Close(context.Background(), CloseOptions{})
		if _, serr := os.Stat(keep); serr != nil {
			t.Errorf("Close deleted %s outside every managed root (sweep skipped: %q, confirmed_gone %v, err %v)",
				foreign, rep.SweepSkipped, rep.ConfirmedGone, err)
		}
	}
	if _, serr := os.Stat(keep); serr != nil {
		t.Errorf("%s was deleted: %v", foreign, serr)
	}
}

// removeProfile never follows a symlinked profile path.
func TestReviewRemoveProfileRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(target, "keep.txt")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	permtest.Symlink(t, target, link)
	b := &Browser{udd: link}
	if err := b.removeProfile(); err == nil {
		t.Error("removeProfile accepted a symlink")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("symlink target damaged: %v", err)
	}
}

// Ancestors of a default directory spelled through a symlink or in another
// case are refused on macOS (case-insensitive file system).
func TestReviewDefaultDirSpellings(t *testing.T) {
	home := t.TempDir()
	e := defaultDirEnv{goos: "darwin", home: home, getenv: func(string) string { return "" }}
	def := filepath.Join(home, "Library", "Application Support", "Google", "Chrome")
	if err := os.MkdirAll(def, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "g")
	permtest.Symlink(t, filepath.Dir(def), link)
	for _, d := range []string{
		filepath.Join(link, "Chrome"),
		filepath.Join(link, "CHROME", "Profile 9"),
		filepath.Join(home, "LIBRARY", "Application Support", "Google", "Chrome", "x", "..", "Default"),
	} {
		if action.CodeOf(checkNotDefaultDirIn(e, d)) != browser.CodeDefaultChromeDir {
			t.Errorf("%s not refused", d)
		}
	}
}

// Once the main process is reaped its process group is never signalled.
func TestReviewNoGroupSignalAfterReap(t *testing.T) {
	b := launchFake(t, fakeOptions(t, fakebrowser.Config{}))
	if err := killPID(b.PID()); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, b.Done(), 5*time.Second, "exit")
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		if err := b.p.signalGroup(sig); !errors.Is(err, errExited) {
			t.Errorf("signalGroup(%v) after reap = %v, want errExited", sig, err)
		}
	}
}

// Concurrent Close calls all return the first report.
func TestReviewConcurrentCloseIsIdempotent(t *testing.T) {
	b := launchFake(t, fakeOptions(t, fakebrowser.Config{}))
	var wg sync.WaitGroup
	reps := make([]CloseReport, 8)
	errs := make([]error, 8)
	for i := range reps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reps[i], errs[i] = b.Close(context.Background(), CloseOptions{Force: i%2 == 0})
		}()
	}
	wg.Wait()
	for i := range reps {
		if errs[i] != nil || reps[i].PID != reps[0].PID || reps[i].EndedBy != reps[0].EndedBy || !reps[i].ConfirmedGone {
			t.Errorf("close %d = %+v, %v; first = %+v", i, reps[i], errs[i], reps[0])
		}
	}
}

// setFakeHome makes home the home directory for the default-profile lookup: HOME, and on Windows
// USERPROFILE (what os.UserHomeDir reads) and LOCALAPPDATA (where browsers keep profiles), so a
// test never touches the real profile directories.
func setFakeHome(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
		t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	}
}
