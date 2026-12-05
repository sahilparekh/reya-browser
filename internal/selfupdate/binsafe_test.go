package selfupdate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

func binFixture(t *testing.T) (dir, exe string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "bin")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	exe = filepath.Join(dir, "reya-browser")
	if err := os.WriteFile(exe, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := permtest.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := permtest.Chmod(exe, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, exe
}

func TestCheckBinaryLocationAcceptsPrivate(t *testing.T) {
	_, exe := binFixture(t)
	if err := CheckBinaryLocation(exe); err != nil {
		t.Fatalf("a binary in a directory only its owner can change was refused: %v", err)
	}
}

func TestCheckBinaryLocationRefusesWritableDir(t *testing.T) {
	dir, exe := binFixture(t)
	if err := permtest.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	err := CheckBinaryLocation(exe)
	if err == nil || !strings.Contains(err.Error(), dir) {
		t.Fatalf("a binary in a directory everyone can write was accepted: %v", err)
	}
}

func TestCheckBinaryLocationRefusesWritableBinary(t *testing.T) {
	_, exe := binFixture(t)
	if err := permtest.Chmod(exe, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := CheckBinaryLocation(exe); err == nil {
		t.Fatal("a binary everyone can write was accepted")
	}
}

func TestCheckBinaryLocationFollowsLink(t *testing.T) {
	dir, exe := binFixture(t)
	if err := permtest.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(t.TempDir(), "links")
	if err := os.Mkdir(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := permtest.Chmod(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(linkDir, "reya-browser")
	permtest.Symlink(t, exe, link)
	if err := CheckBinaryLocation(link); err == nil {
		t.Fatal("a link to a binary in a directory everyone can write was accepted")
	}
}

func TestCheckBinaryLocationRelative(t *testing.T) {
	if err := CheckBinaryLocation("reya-browser"); err == nil {
		t.Fatal("a relative path was accepted")
	}
}
