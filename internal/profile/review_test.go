package profile

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/testpath"
)

// Regression test; the comment describes the behavior before the fix.
// Acquire truncates and rewrites .lock through a hard link: a .lock that is a hard link to a
// file elsewhere gets that file's content replaced by the holder JSON.
func TestReviewAcquireWritesThroughHardLinkedLock(t *testing.T) {
	s, _ := newStore(t)
	mustCreate(t, s, "work")
	outside := filepath.Join(filepath.Dir(s.Root()), "precious.txt")
	writeFile(t, outside, "precious content")
	lock := filepath.Join(s.Root(), "work", LockFile)
	_ = os.Remove(lock)
	if err := os.Link(outside, lock); err != nil {
		t.Skipf("hard links unsupported here: %v", err)
	}
	b, err := s.Acquire("work", "s_aaaaaa")
	if err == nil {
		defer b.Release()
	}
	if got, _ := os.ReadFile(outside); string(got) != "precious content" {
		t.Fatalf("a file outside the profile was rewritten through a hard-linked .lock: now %q (acquire err %v)", got, err)
	}
}

// Regression test; the comment describes the behavior before the fix.
// InUseBy probes the flock by taking it for a moment. A concurrent Acquire in the same
// process (or another daemon) then sees the lock held and fails with PROFILE_IN_USE although
// nobody uses the profile. A dashboard polling List while agents create sessions hits this.
func TestReviewInUseByProbeMakesAcquireFailSpuriously(t *testing.T) {
	s, _ := newStore(t)
	mustCreate(t, s, "work")
	// A second store on the same root stands for a dashboard or a second daemon listing
	// profiles; the same happens within one store, only less often.
	s2, err := Open(Options{Root: s.Root()})
	if err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	for _, st := range []*Store{s, s2, s2, s2} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				_ = st.InUseBy("work")
			}
		}()
	}
	spurious := 0
	for range 5000 {
		b, err := s.Acquire("work", "s_aaaaaa")
		if err != nil {
			spurious++
			continue
		}
		b.Release()
	}
	stop.Store(true)
	wg.Wait()
	if spurious > 0 {
		t.Fatalf("%d of 5000 Acquire calls on a free profile failed while InUseBy ran concurrently", spurious)
	}
}

// Properties that hold.

func TestReviewNameEdgeCases(t *testing.T) {
	bad := []string{
		"", ".", "..", "work.", ".work", "work/", "wo/rk", `wo\rk`, "work\n", "work\x00", " work", "work ",
		"-work", "_work", "ephemeral", "EPHEMERAL", "Ephemeral", "wörk", "workK", "Kork", // Kelvin sign
		"ｗｏｒｋ", "work​", strings.Repeat("a", 65), "a:b", "a*b", "~", "$HOME",
	}
	for _, n := range bad {
		if got, err := NormalizeName(n); err == nil {
			t.Errorf("NormalizeName(%q) = %q, want an error", n, got)
		} else if codeOf(err) != CodeNameInvalid {
			t.Errorf("NormalizeName(%q): code %q", n, codeOf(err))
		}
	}
	good := map[string]string{"Work": "work", "a": "a", "0": "0", "a-b_c": "a-b_c", strings.Repeat("A", 64): strings.Repeat("a", 64)}
	for in, want := range good {
		if got, err := NormalizeName(in); err != nil || got != want {
			t.Errorf("NormalizeName(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func FuzzReviewNormalizeName(f *testing.F) {
	for _, s := range []string{"work", "Work", "../x", "ephemeral", "a/b", "K", "K", "a.b", strings.Repeat("z", 64)} {
		f.Add(s)
	}
	re := regexp.MustCompile(NamePattern)
	root := testpath.Abs("/managed/root")
	f.Fuzz(func(t *testing.T, in string) {
		n, err := NormalizeName(in)
		if err != nil {
			return
		}
		if !re.MatchString(n) || n == ReservedName || n != strings.ToLower(n) {
			t.Fatalf("NormalizeName(%q) = %q escapes the pattern", in, n)
		}
		if strings.ContainsAny(n, "/\\.\x00") || len(n) > 64 {
			t.Fatalf("NormalizeName(%q) = %q contains a path character", in, n)
		}
		if j := filepath.Join(root, n); filepath.Dir(j) != root || filepath.Base(j) != n {
			t.Fatalf("join(%q) = %q leaves the root", n, j)
		}
		if n2, err := NormalizeName(n); err != nil || n2 != n {
			t.Fatalf("not idempotent: %q -> %q (%v)", n, n2, err)
		}
	})
}

// Deleting, renaming or cloning never touches anything through a symlink at the profile
// directory, the destination directory, or inside user-data.
func TestReviewSymlinksNeverReachOutside(t *testing.T) {
	s, _ := newStore(t)
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "keep"), "precious")
	writeFile(t, filepath.Join(outside, "sub", "deep"), "deep")

	mustCreate(t, s, "src")
	ud := filepath.Join(s.Root(), "src", UserDataDir)
	writeFile(t, filepath.Join(ud, "Default", "Cookies"), "cookies")
	permtest.Symlink(t, outside, filepath.Join(ud, "Default", "linkdir"))
	permtest.Symlink(t, filepath.Join(outside, "keep"), filepath.Join(ud, "Default", "linkfile"))
	// A destination that is a (dangling or live) symlink is refused, never written through.
	permtest.Symlink(t, outside, filepath.Join(s.Root(), "dst"))
	if _, err := s.Clone("src", "dst", CloneOptions{}); err == nil {
		t.Fatal("clone into a symlinked destination succeeded")
	}
	if _, err := s.Rename("src", "dst"); err == nil {
		t.Fatal("rename onto a symlinked destination succeeded")
	}
	// A clone skips links and does not copy what they point at.
	if _, err := s.Clone("src", "copy", CloneOptions{}); err != nil {
		t.Fatal(err)
	}
	cd := filepath.Join(s.Root(), "copy", UserDataDir, "Default")
	if present(t, filepath.Join(cd, "linkdir")) || present(t, filepath.Join(cd, "linkfile")) {
		t.Error("the clone carries a symlink")
	}
	if b, _ := os.ReadFile(filepath.Join(cd, "Cookies")); string(b) != "cookies" {
		t.Errorf("the clone lost Cookies: %q", b)
	}
	// Deleting the source removes the links, not their targets.
	if _, err := s.Delete("src", DeleteOptions{Confirm: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Delete("dst", DeleteOptions{Confirm: true}); err == nil {
		t.Fatal("deleting a symlinked profile directory succeeded")
	}
	for _, p := range []string{filepath.Join(outside, "keep"), filepath.Join(outside, "sub", "deep")} {
		if !present(t, p) {
			t.Fatalf("%s was removed", p)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(outside, "keep")); string(b) != "precious" {
		t.Fatalf("outside file changed: %q", b)
	}
	// ForceClose refuses the symlinked profile before looking at processes.
	if _, err := s.ForceClose(t.Context(), "dst", ForceCloseOptions{}); codeOf(err) != CodePathRefused {
		t.Errorf("ForceClose on a symlinked profile: %v", err)
	}
	if _, err := ForceCloseDir(t.Context(), filepath.Join(s.Root(), "dst", UserDataDir), []string{s.Root()}, ForceCloseOptions{}); codeOf(err) != CodePathRefused {
		t.Errorf("ForceCloseDir through a symlinked profile: %v", err)
	}
}

// An unfinished clone that a live holder locks is kept by the sweep; an unlocked one is
// removed; a symlink carrying the marker is never followed.
func TestReviewUnfinishedCloneSweepIsGuarded(t *testing.T) {
	s, _ := newStore(t)
	root := s.Root()
	held := filepath.Join(root, "held")
	writeFile(t, filepath.Join(held, cloningMarker), "")
	l, h, err := TryLock(filepath.Join(held, LockFile))
	if err != nil || h {
		t.Fatal(err, h)
	}
	defer l.Unlock()
	stale := filepath.Join(root, "stale")
	writeFile(t, filepath.Join(stale, cloningMarker), "")
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, cloningMarker), "")
	writeFile(t, filepath.Join(outside, "keep"), "x")
	permtest.Symlink(t, outside, filepath.Join(root, "linked"))
	if _, err := Open(Options{Root: root}); err != nil {
		t.Fatal(err)
	}
	if !present(t, held) || present(t, stale) || !present(t, filepath.Join(outside, "keep")) {
		t.Fatalf("held=%v stale=%v outside=%v", present(t, held), present(t, stale), present(t, filepath.Join(outside, "keep")))
	}
}

// The preferences writer keeps every unknown key and the exact text of numbers, and never adds
// the PDF-external preference.
func FuzzReviewSanitizePrefs(f *testing.F) {
	for _, s := range []string{
		`{}`, `{"a":1}`, `{"big":12345678901234567890,"f":1.50,"e":1E400,"neg":-0}`,
		`{"profile":{"name":"x","exit_type":"Crashed"},"session":{"restore_on_startup":1,"keep":true}}`,
		`{"plugins":{"other":1}}`, `{"profile":"str"}`, `[1]`, `null`, `{"a":1}}`, `{"é":"\ud800"}`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		ud := t.TempDir()
		path := prefsPath(ud)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(in), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := SanitizePrefs(ud); err != nil {
			t.Fatalf("SanitizePrefs(%q): %v", in, err)
		}
		if err := WriteDownloadPrefs(ud, testpath.Abs("/tmp/dl")); err != nil {
			t.Fatalf("WriteDownloadPrefs: %v", err)
		}
		out := decodeNum(t, mustRead(t, path))
		if out == nil {
			t.Fatalf("output is not an object")
		}
		if p, ok := out["plugins"].(map[string]any); ok {
			if _, ok := p["always_open_pdf_externally"]; ok && !strings.Contains(in, "always_open_pdf_externally") {
				t.Fatal("the PDF-external preference was written")
			}
		}
		orig := decodeNumOrNil([]byte(in))
		if orig == nil {
			return // corrupt input: set aside, checked by the package's own tests
		}
		ours := map[string][]string{
			"profile":                    {"exit_type", "exited_cleanly", "password_manager_enabled"},
			"session":                    {"restore_on_startup", "startup_urls"},
			"credentials_enable_service": nil,
			"autofill":                   {"profile_enabled", "credit_card_enabled"},
			"download":                   {"default_directory", "prompt_for_download", "directory_upgrade", "extensions_to_open"},
			"savefile":                   {"default_directory"},
		}
		for k, v := range orig {
			sub, touched := ours[k]
			if !touched {
				if !reflect.DeepEqual(out[k], v) {
					t.Fatalf("key %q changed: %#v -> %#v", k, v, out[k])
				}
				continue
			}
			if obj, ok := v.(map[string]any); ok && sub != nil {
				for kk, vv := range obj {
					if contains(sub, kk) {
						continue
					}
					if !reflect.DeepEqual(out[k].(map[string]any)[kk], vv) {
						t.Fatalf("key %s.%s changed: %#v -> %#v", k, kk, vv, out[k].(map[string]any)[kk])
					}
				}
			}
		}
	})
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if x == y {
			return true
		}
	}
	return false
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func decodeNum(t *testing.T, b []byte) map[string]any {
	t.Helper()
	m := decodeNumOrNil(b)
	if m == nil {
		t.Fatalf("cannot decode %q", b)
	}
	return m
}

func decodeNumOrNil(b []byte) map[string]any {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if dec.Decode(&m) != nil || dec.More() {
		return nil
	}
	return m
}
