package tabs

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"
)

// SafeName never yields a path, a hidden name, "." or "..", or more than
// 200 bytes, and every collision name for it can be built.
func FuzzReviewSafeName(f *testing.F) {
	for _, s := range []string{"report.csv", "../../.bashrc", "a\\b/c", " . .", "x‮gpj.exe", strings.Repeat("é", 150) + ".pdf",
		"a." + strings.Repeat("b", 150), "\x00", "..", ".", "con:aux", "name (1).txt"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		n := SafeName(in)
		if n == "" || n == "." || n == ".." || strings.ContainsAny(n, "/\\\x00") || strings.HasPrefix(n, ".") ||
			len(n) > maxNameBytes || !utf8.ValidString(n) || strings.ContainsRune(n, '‮') {
			t.Fatalf("SafeName(%q) = %q", in, n)
		}
		if SafeName(n) != n {
			t.Fatalf("SafeName is not idempotent: %q -> %q -> %q", in, n, SafeName(n))
		}
		for _, i := range []int{1, 9, 10, 99, 100, 9999} {
			c := candidate(n, i)
			if c == "" || strings.ContainsAny(c, "/\\") || strings.HasPrefix(c, ".") || len(c) > 255 {
				t.Fatalf("candidate(%q, %d) = %q", n, i, c)
			}
		}
	})
}

// Whatever path is asked for, a file the allow-list accepts is a regular,
// non-hidden file inside the root, and never the secret outside it.
func FuzzReviewAllowList(f *testing.F) {
	base := f.TempDir()
	base, _ = filepath.EvalSymlinks(base)
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(root, "sub", "deep"), filepath.Join(root, ".git"), outside} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			f.Fatal(err)
		}
	}
	write := func(p, s string) {
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			f.Fatal(err)
		}
	}
	write(filepath.Join(outside, "secret"), "SECRET")
	write(filepath.Join(root, "ok.txt"), "ok")
	write(filepath.Join(root, "sub", "deep", "f.txt"), "ok")
	write(filepath.Join(root, ".git", "config"), "HIDDEN")
	write(filepath.Join(root, ".env"), "HIDDEN")
	links := map[string]string{
		"out":          filepath.Join(outside, "secret"),
		"outdir":       outside,
		"sub/up":       "../../outside/secret",
		"sub/self":     ".",
		"sub/loop":     "loop",
		"visible":      ".env",
		"gitdir":       ".git",
		"sub/deep/rel": "../../ok.txt",
	}
	for name, to := range links {
		if err := os.Symlink(to, filepath.Join(root, name)); err != nil {
			f.Fatal(err)
		}
	}
	_ = syscall.Mkfifo(filepath.Join(root, "fifo"), 0o600)
	p := UploadPolicy{Roots: []string{root}, Home: base, DataDir: filepath.Join(base, "data")}
	for _, s := range []string{"ok.txt", "out", "outdir/secret", "sub/up", "sub/self/self/ok.txt", "visible", "gitdir/config",
		"sub/deep/rel", "../outside/secret", "sub/../../outside/secret", "fifo", "OK.TXT", "sub/loop", ".env", "./ok.txt", "//ok.txt"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, rel string) {
		if strings.ContainsRune(rel, 0) {
			return
		}
		got, err := p.Check(root + "/" + rel)
		if err != nil {
			if code(err) == "" {
				t.Fatalf("%q: error without a code: %v", rel, err)
			}
			return
		}
		r, rerr := filepath.Rel(root, got.Path)
		if rerr != nil || r == "." || strings.HasPrefix(r, "..") {
			t.Fatalf("%q: allowed %s outside the root", rel, got.Path)
		}
		for _, part := range strings.Split(r, string(filepath.Separator)) {
			if strings.HasPrefix(part, ".") {
				t.Fatalf("%q: allowed hidden %s", rel, got.Path)
			}
		}
		fi, serr := os.Lstat(got.Path)
		if serr != nil || !fi.Mode().IsRegular() {
			t.Fatalf("%q: allowed %s (%v %v)", rel, got.Path, fi, serr)
		}
		if b, _ := os.ReadFile(got.Path); string(b) == "SECRET" || string(b) == "HIDDEN" {
			t.Fatalf("%q: allowed %s which holds %s", rel, got.Path, b)
		}
	})
}
