//go:build darwin

package cft

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// Files this package writes are created by a plain process, so macOS does not
// attach the quarantine attribute that makes Gatekeeper prompt on first run.
func TestNoQuarantineAttribute(t *testing.T) {
	if !canRunScripts() {
		t.Skip("cannot execute scripts here")
	}
	c := newCDN(t, true)
	c.addRelease("Stable", "140.0.1.2", PlatformMacARM64)
	m := newManager(t, c, PlatformMacARM64)
	in, err := m.Install(context.Background(), "stable")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	err = filepath.Walk(in.Dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		buf := make([]byte, 256)
		_, gerr := unix.Lgetxattr(p, "com.apple.quarantine", buf)
		if !errors.Is(gerr, unix.ENOATTR) {
			t.Errorf("%s: quarantine attribute present or unreadable: %v", p, gerr)
		}
		checked++
		return nil
	})
	if err != nil || checked < 5 {
		t.Fatalf("walked %d files: %v", checked, err)
	}
}
