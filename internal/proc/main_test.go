package proc

import (
	"os"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/proc/fakechrome"
)

func TestMain(m *testing.M) {
	fakechrome.RunIfRequested()
	os.Exit(m.Run())
}

// gone reports whether pid no longer runs (absent or a zombie).
func gone(t *testing.T, pid int) bool {
	t.Helper()
	p, err := Info(pid)
	if IsNotFound(err) {
		return true
	}
	if err != nil {
		t.Fatalf("Info(%d): %v", pid, err)
	}
	return p.Zombie
}

// profileDir returns a managed root and a profile dir "name" inside it.
func profileDir(t *testing.T, root, name string) string {
	t.Helper()
	d := root + "/" + name
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}
