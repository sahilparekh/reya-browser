package secretlog

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// Counts are kept in the file, not in the process: a second counter on the same directory (a
// restarted service, another command) goes on from where the first stopped.
func TestStrikesSurviveReopen(t *testing.T) {
	dir := t.TempDir()
	a := OpenStrikes(dir)
	for i := 1; i <= 2; i++ {
		n, err := a.Add("PIN", "output", time.Now())
		if err != nil || n != i {
			t.Fatalf("Add %d = %d, %v", i, n, err)
		}
	}
	b := OpenStrikes(dir)
	if n, err := b.Count("PIN"); err != nil || n != 2 {
		t.Fatalf("reopened count = %d, %v", n, err)
	}
	if n, err := b.Add("PIN", "input", time.Now()); err != nil || n != 3 {
		t.Fatalf("Add after reopen = %d, %v", n, err)
	}
	if n, _ := a.Count("PIN"); n != 3 {
		t.Fatalf("the first counter did not see the second's strike: %d", n)
	}
	if n, _ := a.Count("OTHER"); n != 0 {
		t.Fatalf("an unknown name counts %d", n)
	}
	ls, err := a.List()
	if err != nil || len(ls) != 1 || ls[0].Name != "PIN" || ls[0].Count != 3 || ls[0].Where != "input" {
		t.Fatalf("List = %+v, %v", ls, err)
	}
	// Windows has no owner-only mode bits; the data directory's access list guards the file there.
	if fi, err := os.Stat(filepath.Join(dir, StrikesFile)); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Fatalf("file mode: %v %v", fi, err)
	}
	got, err := b.Clear("PIN")
	if err != nil || len(got) != 1 {
		t.Fatalf("Clear = %v, %v", got, err)
	}
	if n, _ := a.Count("PIN"); n != 0 {
		t.Fatalf("count after clear = %d", n)
	}
}

// A file that cannot be parsed is an error for every reader until every count is cleared.
func TestStrikesUnreadableFileFailsClosed(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, StrikesFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := OpenStrikes(dir)
	if _, err := s.Count("PIN"); err == nil {
		t.Fatal("a broken file counted as no strikes")
	}
	if _, err := s.Add("PIN", "output", time.Now()); err == nil {
		t.Fatal("a broken file was added to")
	}
	if _, err := s.Clear("PIN"); err == nil {
		t.Fatal("one name was cleared from a broken file")
	}
	if _, err := s.Clear("*"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Count("PIN"); err != nil || n != 0 {
		t.Fatalf("after clearing all: %d, %v", n, err)
	}
}
