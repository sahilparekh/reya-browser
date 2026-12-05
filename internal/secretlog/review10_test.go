package secretlog

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

// Concurrent writers on one Log, rotating often: every entry is kept (Keep is large enough to
// hold them all), each line parses, and the files stay owner-only.
func TestReviewConcurrentAppendsWithRotation(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, Options{MaxBytes: 600, Keep: 500})
	if err != nil {
		t.Fatal(err)
	}
	const writers, each = 8, 40
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				if err := l.Append(Entry{Action: ActionUsed, Name: fmt.Sprintf("W%d_%02d", w, i), Session: "work", Site: "app.test"}); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	es, skipped, err := Read(dir, 500)
	if err != nil || skipped != 0 || len(es) != writers*each {
		t.Fatalf("read %d entries, %d skipped, %v; want %d", len(es), skipped, err, writers*each)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, FileName+"*"))
	for _, m := range matches {
		if _, err := os.Lstat(m); err != nil || permtest.Perm(t, m) != 0o600 {
			t.Errorf("%s: not private (%v)", m, err)
		}
	}
}

// Two writers on one directory (the service and a second process, such as `reya-browser login`
// with its own engine) rotate the same files. No entry may be lost when Keep holds them all.
func TestReviewTwoWritersOnOneDirectoryLoseEntries(t *testing.T) {
	dir := t.TempDir()
	var logs []*Log
	for range 2 {
		l, err := Open(dir, Options{MaxBytes: 600, Keep: 500})
		if err != nil {
			t.Fatal(err)
		}
		logs = append(logs, l)
	}
	const each = 150
	var wg sync.WaitGroup
	for w, l := range logs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				_ = l.Append(Entry{Action: ActionUsed, Name: fmt.Sprintf("P%d_%03d", w, i), Session: "work", Site: "app.test"})
			}
		}()
	}
	wg.Wait()
	es, skipped, err := Read(dir, 500)
	if err != nil || len(es)+skipped != 2*each {
		t.Fatalf("read %d entries (%d skipped, %v); want %d", len(es), skipped, err, 2*each)
	}
}

// The log file replaced by a symbolic link is refused, and nothing is written through the link.
func TestReviewSymlinkedLogFileIsRefused(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(outside, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	permtest.Symlink(t, outside, filepath.Join(dir, FileName))
	l, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append(Entry{Action: ActionUsed, Name: "ACME_PASS"}); err == nil {
		t.Error("an entry was written through a symbolic link")
	}
	if b, _ := os.ReadFile(outside); string(b) != "keep\n" {
		t.Errorf("the link's target changed: %q", b)
	}
}

// The package promises a 0700 directory. A directory that exists already with looser
// permissions is used as it is.
func TestReviewOpenKeepsALooseDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := permtest.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	l, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append(Entry{Action: ActionUsed, Name: "ACME_PASS"}); err != nil {
		t.Fatal(err)
	}
	if got := permtest.Perm(t, dir); got != 0o700 {
		t.Errorf("the log's directory is %v, not 0700", got)
	}
}

// Fields an agent chose (names, sites) cannot forge lines, and very long ones are cut.
func TestReviewLogFieldsCannotForgeLines(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", 10000)
	if err := l.Append(Entry{Action: ActionRefused, Name: "A\r\n{\"action\":\"used\"}", Session: long,
		Site: "https://app.test {\"forged\":1}", Detail: long}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(l.Path())
	if strings.Count(string(raw), "\n") != 1 || len(raw) > 1200 {
		t.Errorf("one entry wrote %d lines, %d bytes", strings.Count(string(raw), "\n"), len(raw))
	}
	es, skipped, _ := Read(dir, 0)
	if len(es) != 1 || skipped != 0 || es[0].Action != ActionRefused {
		t.Errorf("entries = %+v (%d skipped)", es, skipped)
	}
}
