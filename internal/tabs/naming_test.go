package tabs

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSafeName(t *testing.T) {
	long := strings.Repeat("é", 150) + ".csv" // 304 bytes
	cases := []struct{ in, want string }{
		{"report.csv", "report.csv"},
		{"../../.bashrc", "bashrc"},
		{`..\..\evil.exe`, "evil.exe"},
		{"/etc/passwd", "passwd"},
		{".hidden", "hidden"},
		{"...", "download"},
		{"", "download"},
		{"  ", "download"},
		{"a\x00b\nc\x7f.txt", "abc.txt"},
		{"invoice‮txt.exe", "invoicetxt.exe"},
		{"trailing. . ", "trailing"},
		{"a:b.txt", "a_b.txt"},
		{"..", "download"},
		{"dir/", "download"},
	}
	for _, c := range cases {
		if got := SafeName(c.in); got != c.want {
			t.Errorf("SafeName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	got := SafeName(long)
	if len(got) > maxNameBytes || !strings.HasSuffix(got, ".csv") || !utf8.ValidString(got) {
		t.Errorf("long name: %d bytes %q", len(got), got)
	}
	for _, c := range cases {
		n := SafeName(c.in)
		if strings.ContainsAny(n, `/\`) || strings.HasPrefix(n, ".") || n == "." || n == ".." {
			t.Errorf("unsafe result %q for %q", n, c.in)
		}
	}
}

func TestClaimNameNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "report.csv"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "guid-1")
	os.WriteFile(src, []byte("new"), 0o600)
	got, err := ClaimName(dir, "report.csv", src)
	if err != nil || filepath.Base(got) != "report (1).csv" {
		t.Fatalf("ClaimName = %q, %v", got, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "report.csv")); string(b) != "old" {
		t.Error("the existing file was overwritten")
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Error("the source is still there")
	}
	// Concurrent claims of one name all get their own file.
	var wg sync.WaitGroup
	names := make([]string, 8)
	for i := range names {
		s := filepath.Join(dir, "g"+string(rune('a'+i)))
		os.WriteFile(s, []byte{byte(i)}, 0o600)
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := ClaimName(dir, "same.bin", s)
			if err != nil {
				t.Error(err)
			}
			names[i] = p
		}()
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, n := range names {
		if seen[n] {
			t.Errorf("two downloads claimed %s", n)
		}
		seen[n] = true
	}
	// A suffix keeps the name within the length cap.
	long := strings.Repeat("x", 300) + ".txt"
	for range 2 {
		s := filepath.Join(dir, "glong")
		os.WriteFile(s, nil, 0o600)
		p, err := ClaimName(dir, long, s)
		if err != nil || len(filepath.Base(p)) > maxNameBytes || !strings.HasSuffix(p, ".txt") {
			t.Errorf("long claim %q %v", p, err)
		}
	}
	if _, err := ClaimName(dir, "x", filepath.Join(dir, "missing")); err == nil {
		t.Error("claiming a missing file worked")
	}
}

func TestCreateNamed(t *testing.T) {
	dir := t.TempDir()
	a, err := CreateNamed(dir, "../up.txt", []byte("1"))
	if err != nil || a != filepath.Join(dir, "up.txt") {
		t.Fatalf("%q %v", a, err)
	}
	b, err := CreateNamed(dir, "up.txt", []byte("2"))
	if err != nil || b != filepath.Join(dir, "up (1).txt") {
		t.Fatalf("%q %v", b, err)
	}
}
