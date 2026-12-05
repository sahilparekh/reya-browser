package osperm_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/osperm"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

// isPrivate reports whether nobody but the owner can reach p and it is ours.
func isPrivate(t *testing.T, p string) bool {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return !osperm.TooOpen(p, fi, 0o077) && !osperm.OwnedByOther(p, fi)
}

// openDir returns a directory whose new files would, left alone, be readable by everyone.
func openDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "open")
	if err := os.Mkdir(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := permtest.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCreatePrivate(t *testing.T) {
	dir := openDir(t)
	p := filepath.Join(dir, "secret")
	f, err := osperm.CreatePrivate(p)
	if err != nil {
		t.Fatal(err)
	}
	if !isPrivate(t, p) {
		t.Error("a file made by CreatePrivate is reachable by others")
	}
	if _, err := f.WriteString("abc"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := osperm.CreatePrivate(p); !errors.Is(err, fs.ErrExist) {
		t.Errorf("CreatePrivate over an existing file: %v, want ErrExist", err)
	}
	if got, _ := os.ReadFile(p); string(got) != "abc" {
		t.Errorf("content %q", got)
	}
}

func TestCreateTempPrivate(t *testing.T) {
	dir := openDir(t)
	f, err := osperm.CreateTempPrivate(dir, ".token-*.tmp")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	base := filepath.Base(f.Name())
	if filepath.Dir(f.Name()) != dir || !strings.HasPrefix(base, ".token-") || !strings.HasSuffix(base, ".tmp") {
		t.Errorf("name %q does not follow the pattern", f.Name())
	}
	if !isPrivate(t, f.Name()) {
		t.Error("a file made by CreateTempPrivate is reachable by others")
	}
	if _, err := osperm.CreateTempPrivate(dir, "a/b*"); err == nil {
		t.Error("a pattern with a separator was accepted")
	}
}

func TestOpenAppendPrivate(t *testing.T) {
	dir := openDir(t)
	p := filepath.Join(dir, "log")
	for _, s := range []string{"one\n", "two\n"} {
		f, err := osperm.OpenAppendPrivate(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	if got, _ := os.ReadFile(p); string(got) != "one\ntwo\n" {
		t.Errorf("content %q", got)
	}
	if !isPrivate(t, p) {
		t.Error("a file made by OpenAppendPrivate is reachable by others")
	}
	link := filepath.Join(dir, "link")
	permtest.Symlink(t, p, link)
	if _, err := osperm.OpenAppendPrivate(link); !errors.Is(err, syscall.ELOOP) {
		t.Errorf("OpenAppendPrivate through a symlink: %v, want ELOOP", err)
	}
}

// RestrictFile works on a handle Go opened (which has no right to change the access list).
func TestRestrictFileOnGoHandle(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := permtest.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := osperm.RestrictFile(f, 0o600); err != nil {
		t.Fatal(err)
	}
	if !isPrivate(t, p) {
		t.Error("still reachable by others after RestrictFile")
	}
}
