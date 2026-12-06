package tabs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

func TestUploadAllowList(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "a", "b")
	sibling := filepath.Join(base, "a", "bc")
	data := filepath.Join(base, "data")
	mk := func(p, content string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ok := mk(filepath.Join(root, "doc.txt"), "hello")
	nested := mk(filepath.Join(root, "sub", "deep.txt"), "x")
	nfd := mk(filepath.Join(root, "café.txt"), "x") // decomposed é, as macOS names arrive
	hidden := mk(filepath.Join(root, ".ssh", "id_rsa"), "key")
	dotfile := mk(filepath.Join(root, ".env"), "k=v")
	outside := mk(filepath.Join(sibling, "x.txt"), "x")
	big := mk(filepath.Join(root, "big.bin"), strings.Repeat("z", 100))
	inData := mk(filepath.Join(data, "vault.json"), "{}")
	sessDL := mk(filepath.Join(data, "downloads", "s1", "r.csv"), "x")
	otherDL := mk(filepath.Join(data, "downloads", "s2", "r.csv"), "x")
	layoutDL := mk(filepath.Join(data, "sessions", "s1", "downloads", "r.csv"), "x")
	linkOut := filepath.Join(root, "escape.txt")
	permtest.Symlink(t, outside, linkOut)
	linkIn := filepath.Join(sibling, "into-root.txt")
	permtest.Symlink(t, ok, linkIn)
	pol := UploadPolicy{Roots: []string{root, data}, DownloadDir: filepath.Join(data, "downloads", "s1"),
		DownloadsRoot: filepath.Join(data, "downloads"), DataDir: data, MaxBytes: 50}

	// On Windows a path must be spelled inside a root before anything is resolved, so a link from
	// outside into a root is refused there.
	intoRootWant := ""
	if lexicalRootCheck {
		intoRootWant = string(CodeUploadPathNotAllowed)
	}
	cases := []struct {
		name string
		path string
		want string // "" = allowed, else the code
	}{
		{"plain file", ok, ""},
		{"nested", nested, ""},
		{"NFD name", nfd, ""},
		{"symlink into the root", linkIn, intoRootWant},
		{"session download", sessDL, ""},
		{"another session's download", otherDL, string(CodeUploadPathNotAllowed)},
		{"a folder named like a session's, not its own", layoutDL, string(CodeUploadPathNotAllowed)},
		{"relative", "doc.txt", string(CodeUploadPathNotAllowed)},
		{"empty", "", string(CodeUploadPathNotAllowed)},
		{"directory", filepath.Join(root, "sub"), string(CodeUploadNotAFile)},
		{"the root itself", root, string(CodeUploadPathNotAllowed)},
		{"missing", filepath.Join(root, "nope.txt"), string(CodeUploadNotFound)},
		{"sibling with a shared prefix", outside, string(CodeUploadPathNotAllowed)},
		{"symlink out of the root", linkOut, string(CodeUploadPathNotAllowed)},
		{"dot dir", hidden, string(CodeUploadPathNotAllowed)},
		{"dotfile", dotfile, string(CodeUploadPathNotAllowed)},
		{"traversal", filepath.Join(root, "..", "bc", "x.txt"), string(CodeUploadPathNotAllowed)},
		{"too large", big, string(CodeUploadTooLarge)},
		{"data dir", inData, string(CodeUploadPathNotAllowed)},
		{"system file", systemFile(), string(CodeUploadPathNotAllowed)},
	}
	for _, c := range cases {
		f, err := pol.Check(c.path)
		if got := string(code(err)); got != c.want {
			t.Errorf("%s (%s): code %q, want %q (%v)", c.name, c.path, got, c.want, err)
		}
		if err == nil && (f.Path == "" || !filepath.IsAbs(f.Path)) {
			t.Errorf("%s: path %q", c.name, f.Path)
		}
		if err != nil && c.want == string(CodeUploadPathNotAllowed) && !strings.Contains(err.Error(), root) {
			t.Errorf("%s: the hint does not list the roots: %v", c.name, err)
		}
	}
	// A root that is / still refuses system folders.
	everything := UploadPolicy{Roots: []string{filepath.VolumeName(systemFile()) + string(filepath.Separator)}}
	if _, err := everything.Check(systemFile()); code(err) != CodeUploadPathNotAllowed {
		t.Errorf("%s under the root of its volume: %v", systemFile(), err)
	}
	if runtime.GOOS == "darwin" {
		home := filepath.Join(base, "home")
		kc := mk(filepath.Join(home, "Library", "Keychains", "login.keychain-db"), "x")
		p := UploadPolicy{Roots: []string{home}, Home: home}
		if _, err := p.Check(kc); code(err) != CodeUploadPathNotAllowed {
			t.Errorf("keychain: %v", err)
		}
	}
	// Hidden files are allowed only when asked for.
	open := pol
	open.AllowHidden = true
	if _, err := open.Check(hidden); err != nil {
		t.Errorf("allow hidden: %v", err)
	}
	// Counts and totals.
	if _, err := pol.CheckAll(nil); code(err) != CodeInvalidArgs {
		t.Errorf("no files: %v", err)
	}
	few := UploadPolicy{Roots: []string{root}, MaxFiles: 1}
	if _, err := few.CheckAll([]string{ok, nested}); code(err) != CodeUploadTooMany {
		t.Errorf("too many: %v", err)
	}
	small := UploadPolicy{Roots: []string{root}, MaxBytes: 5}
	if _, err := small.CheckAll([]string{ok, nested}); code(err) != CodeUploadTooLarge {
		t.Errorf("total too large: %v", err)
	}
	// A hidden folder above the root does not count.
	hiddenRoot := filepath.Join(base, ".local", "share", "app", "sessions", "s1", "uploads")
	f := mk(filepath.Join(hiddenRoot, "x.txt"), "x")
	if _, err := (UploadPolicy{StagingDir: hiddenRoot}).Check(f); err != nil {
		t.Errorf("staging folder under a hidden folder: %v", err)
	}
}

func TestUploadAllowListNormalization(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("only macOS file systems treat composed and decomposed names as one")
	}
	base, _ := filepath.EvalSymlinks(t.TempDir())
	root := filepath.Join(base, "Caf\u00e9") // composed
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(root, "x.txt")
	os.WriteFile(f, []byte("x"), 0o600)
	viaNFD := filepath.Join(base, "Cafe\u0301", "x.txt") // decomposed spelling of the same folder
	if _, err := os.Stat(viaNFD); err != nil {
		t.Skipf("this file system does not normalize names: %v", err)
	}
	if _, err := (UploadPolicy{Roots: []string{root}}).Check(viaNFD); err != nil {
		t.Errorf("decomposed path into a composed root: %v", err)
	}
	other := filepath.Join(base, "Cafe")
	os.MkdirAll(other, 0o700)
	g := filepath.Join(other, "y.txt")
	os.WriteFile(g, []byte("y"), 0o600)
	if _, err := (UploadPolicy{Roots: []string{root}}).Check(g); code(err) != CodeUploadPathNotAllowed {
		t.Errorf("a different folder passed: %v", err)
	}
}

// systemFile is a file in a system folder of this OS.
func systemFile() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("SystemRoot"), "System32", "drivers", "etc", "hosts")
	}
	return "/etc/hosts"
}

// The session's own download folder is a place files may come from wherever it is, even inside
// the data folder; the guard can still refuse its files, and the application's own folders are
// refused inside any root.
func TestUploadOwnFoldersAndGuard(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mk := func(p string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	dl := filepath.Join(base, "dl", "s1")
	logs := filepath.Join(base, "home", "logs")
	file := mk(filepath.Join(dl, "export.json"))
	logFile := mk(filepath.Join(logs, "service.log"))
	tok := mk(filepath.Join(base, "home", "tok"))
	pol := UploadPolicy{Roots: []string{dl, filepath.Join(base, "home")}, DownloadDir: dl, DownloadsRoot: filepath.Join(base, "dl"),
		Refused: []string{logs, tok}}
	if _, err := pol.Check(file); err != nil {
		t.Errorf("own download: %v", err)
	}
	for _, p := range []string{logFile, tok} {
		if _, err := pol.Check(p); code(err) != CodeUploadPathNotAllowed {
			t.Errorf("%s: %v", p, err)
		}
	}
	refused := errors.New("refused")
	pol.Guard = func(real string) error {
		if Within(real, dl) {
			return refused
		}
		return nil
	}
	if _, err := pol.Check(file); !errors.Is(err, refused) {
		t.Errorf("guarded download: %v", err)
	}
}
