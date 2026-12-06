package osperm_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/osperm"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

func TestRestrictAndCheck(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "d")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{dir, file} {
		if err := permtest.Chmod(p, 0o755); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if !osperm.TooOpen(p, fi, 0o077) {
			t.Errorf("%s: open to everyone, but TooOpen says no", p)
		}
		if !osperm.NeedsRestrict(p, fi, 0o700) {
			t.Errorf("%s: NeedsRestrict says no", p)
		}
		if osperm.OwnedByOther(p, fi) {
			t.Errorf("%s: a file this test made is reported as another user's", p)
		}
		if err := osperm.Restrict(p, 0o700); err != nil {
			t.Fatal(err)
		}
		fi, _ = os.Lstat(p)
		if osperm.TooOpen(p, fi, 0o077) || osperm.TooOpen(p, fi, 0o022) {
			t.Errorf("%s: still open after Restrict", p)
		}
		// Windows has no mode bits: permtest reports a private file as 0600 and a private
		// directory as 0700.
		if got := permtest.Perm(t, p); got != 0o700 && !(runtime.GOOS == "windows" && got == 0o600 && p == file) {
			t.Errorf("%s: perm %#o after Restrict(0700)", p, got)
		}
	}
	// A file opened for reading reports the same.
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fi, _ := f.Stat()
	if osperm.TooOpenFile(f, fi, 0o077) || osperm.OwnedByOtherFile(f, fi) {
		t.Error("open file: reported open or foreign after Restrict")
	}
}

func TestReadOnlyOpenToOthers(t *testing.T) {
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := osperm.Restrict(file, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := permtest.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Lstat(file)
	if !osperm.TooOpen(file, fi, 0o077) {
		t.Error("readable by others, but TooOpen(0o077) says no")
	}
	if osperm.TooOpen(file, fi, 0o022) {
		t.Error("only readable by others, but TooOpen(0o022) says writable")
	}
}

func TestReplace(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if err := os.WriteFile(a, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := osperm.Replace(a, b); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(b); string(got) != "new" {
		t.Fatalf("got %q", got)
	}
}
