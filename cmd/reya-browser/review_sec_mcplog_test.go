//go:build unix

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The daemon's --log-file refuses a symbolic link and makes an existing log private, because
// the log names sessions, pages and profiles. The log of `mcp --log-file` must be as careful.

func TestReviewMCPLogFollowsSymlink(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(victim, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "mcp.log")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	// The daemon's opener refuses the same path.
	if f, err := openLogFile(link); err == nil {
		f.Close()
		t.Fatal("the daemon log opener followed a symlink too")
	}
	f, err := openMCPLog(link)
	if err != nil {
		return // refused, as wanted
	}
	_, _ = f.WriteString("log line\n")
	f.Close()
	b, _ := os.ReadFile(victim)
	t.Fatalf("openMCPLog followed the symlink %s and appended to its target, which now holds %q", link, b)
}

func TestReviewMCPLogLeavesExistingLogReadableByOthers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.log")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := openMCPLog(path)
	if err != nil {
		return // refused: also private
	}
	defer f.Close()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("an existing log opened by `mcp --log-file` keeps mode %#o; the daemon's opener makes it 0600", fi.Mode().Perm())
	}
}
