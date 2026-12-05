//go:build unix

package cft

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A DT_NEEDED entry naming a FIFO (or a terminal, /dev/stdin, ...) blocks
// MissingLibraries forever: elf.Open on a FIFO waits for a writer and there
// is no timeout or context. During Install this hangs while holding the
// install lock.
func TestReviewMissingLibrariesBlocksOnFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("mkfifo:", err)
	}
	bin := filepath.Join(dir, "chrome")
	writeELF(t, bin, 62, []string{fifo}, "")
	done := make(chan struct{})
	go func() {
		MissingLibraries(bin, dir)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("MissingLibraries still blocked after 2s on a FIFO named by DT_NEEDED")
		// Unblock the reader so no goroutine is left behind.
		if f, err := os.OpenFile(fifo, os.O_WRONLY, 0); err == nil {
			f.Close()
		}
		<-done
	}
}
