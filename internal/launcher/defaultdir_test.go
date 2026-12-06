package launcher

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

// fsCalls counts the file system calls a check makes, per path. Each
// EvalSymlinks walks every component of its path (on Windows with one
// FindFirstFile per component on top), so their number is the check's cost.
type fsCalls struct {
	evals, lstats map[string]int
}

// countingResolver returns a resolver whose file system calls are counted.
func countingResolver() (*resolver, *fsCalls) {
	c := &fsCalls{evals: map[string]int{}, lstats: map[string]int{}}
	r := newResolver()
	r.evalSymlinks = func(p string) (string, error) { c.evals[p]++; return filepath.EvalSymlinks(p) }
	r.lstat = func(p string) (os.FileInfo, error) { c.lstats[p]++; return os.Lstat(p) }
	return r, c
}

func total(m map[string]int) (n int) {
	for _, v := range m {
		n += v
	}
	return n
}

// One check resolves each path at most once, and only a handful of paths:
// the directory under test, the home directory and the nearest existing
// parent of each candidate default directory. The check once resolved the
// directory under test again for every candidate (and walked missing
// parents one EvalSymlinks at a time), some two hundred resolutions and
// thousands of file system calls per check, which on a busy Windows host
// took tens of seconds per browser launch.
func TestDefaultDirCheckCost(t *testing.T) {
	for _, goos := range []string{"darwin", "linux", "windows"} {
		home := t.TempDir()
		e := defaultDirEnv{goos: goos, home: home, getenv: func(string) string { return "" }}
		cands := defaultChromeDirs(e)
		// The parent all candidates share exists, and so does one candidate,
		// as on a host with one browser installed.
		if err := os.MkdirAll(cands[0], 0o700); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(t.TempDir(), "profiles")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, d := range []string{dir, filepath.Join(dir, "not-yet", "made")} {
			r, c := countingResolver()
			if err := checkNotDefaultDirWith(r, e, d); err != nil {
				t.Fatalf("%s: %s refused: %v", goos, d, err)
			}
			for p, n := range c.evals {
				if n > 1 {
					t.Errorf("%s: %s resolved %d times in one check", goos, p, n)
				}
			}
			for p, n := range c.lstats {
				if n > 1 {
					t.Errorf("%s: %s looked up %d times in one check", goos, p, n)
				}
			}
			// dir, home, the existing candidate and the few distinct
			// existing parents of the missing ones.
			if n := total(c.evals); n > 8 {
				t.Errorf("%s: one check of %s made %d resolutions, want at most 8: %v", goos, d, n, c.evals)
			}
			if n, max := total(c.lstats), 3*len(cands)+4; n > max {
				t.Errorf("%s: one check of %s made %d lookups, want at most %d", goos, d, n, max)
			}
		}
	}
}

// Nothing is remembered across checks: a default directory that appears,
// as a link to a directory already in use, is refused by the next check.
func TestDefaultDirCheckSeesLaterLink(t *testing.T) {
	home := t.TempDir()
	e := defaultDirEnv{goos: "linux", home: home, getenv: func(string) string { return "" }}
	target := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := checkNotDefaultDirIn(e, target); err != nil {
		t.Fatalf("before the link: %v", err)
	}
	def := filepath.Join(home, ".config", "google-chrome")
	if err := os.MkdirAll(filepath.Dir(def), 0o700); err != nil {
		t.Fatal(err)
	}
	permtest.Symlink(t, target, def)
	for _, d := range []string{target, filepath.Join(target, "Default")} {
		if err := checkNotDefaultDirIn(e, d); action.CodeOf(err) != browser.CodeDefaultChromeDir {
			t.Errorf("%s, the target of a default directory link, not refused: %v", d, err)
		}
	}
}
