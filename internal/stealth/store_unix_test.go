//go:build unix

package stealth

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// A FIFO in place of a file is refused without waiting for a writer, both
// when it is there before the check and when it is opened directly.
func TestFIFORefusedWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(PersonaPath(dir), 0o600); err != nil {
		t.Skip("mkfifo:", err)
	}
	prefsDir := filepath.Join(dir, "Default")
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := LoadPersona(dir); action.CodeOf(err) != CodePersonaInvalid {
			t.Errorf("LoadPersona: %v", err)
		}
		if _, err := openRegular(PersonaPath(dir)); err != errNotRegular {
			t.Errorf("openRegular: %v", err)
		}
		if err := syscall.Mkdir(prefsDir, 0o700); err != nil {
			t.Error(err)
			return
		}
		if err := syscall.Mkfifo(filepath.Join(prefsDir, "Preferences"), 0o600); err != nil {
			t.Error(err)
			return
		}
		if err := WritePrefs(dir, map[string]any{"intl.accept_languages": "de-DE,de"}); action.CodeOf(err) != CodePersonaIO {
			t.Errorf("WritePrefs: %v", err)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked on a FIFO")
	}
}
