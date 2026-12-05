package selfupdate

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// These tests cover the Windows release format, install layouts and binary swap on any system.

func makeZip(t *testing.T, files map[string]string, dirs ...string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, d := range dirs {
		if _, err := zw.Create(d + "/"); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "a.zip")
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestArchiveNameWindowsIsZip(t *testing.T) {
	v, _ := ParseVersion("0.3.0")
	if got := ArchiveName(v, "windows", "arm64"); got != "reya-browser_0.3.0_windows_arm64.zip" {
		t.Errorf("windows: %s", got)
	}
	if got := ArchiveName(v, "linux", "amd64"); got != "reya-browser_0.3.0_linux_amd64.tar.gz" {
		t.Errorf("linux: %s", got)
	}
}

func TestExtractZip(t *testing.T) {
	const exe = "reya-browser.exe"
	extract := func(archive string, limit int64) (string, error) {
		var out bytes.Buffer
		err := extractBinaryNamed(archive, exe, &out, limit)
		return out.String(), err
	}
	got, err := extract(makeZip(t, map[string]string{exe: "MZ new", "LICENSE": "l", "README.md": "r"}), 1<<20)
	if err != nil || got != "MZ new" {
		t.Fatalf("good zip: %q %v", got, err)
	}
	for _, c := range []struct {
		name  string
		files map[string]string
		dirs  []string
		limit int64
		want  string
	}{
		{"parent path", map[string]string{"../evil": "x", exe: "x"}, nil, 1 << 20, "unsafe path"},
		{"backslash", map[string]string{`..\evil`: "x", exe: "x"}, nil, 1 << 20, "unsafe path"},
		{"absolute", map[string]string{"/evil": "x", exe: "x"}, nil, 1 << 20, "unsafe path"},
		{"nested binary", map[string]string{"bin/" + exe: "x"}, nil, 1 << 20, "holds no"},
		{"binary is a directory", nil, []string{exe}, 1 << 20, "not a single regular file"},
		{"too large", map[string]string{exe: strings.Repeat("x", 200)}, nil, 100, "more than the 100"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := extract(makeZip(t, c.files, c.dirs...), c.limit)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
	// A tar.gz is still told apart from a zip by its content, not its name.
	tgz := filepath.Join(t.TempDir(), "x.zip")
	if err := os.WriteFile(tgz, makeArchive(t, entry{name: exe, body: "from tar"}), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := extract(tgz, 1<<20); err != nil || got != "from tar" {
		t.Errorf("tar.gz: %q %v", got, err)
	}
}

func TestDetectWindowsManagers(t *testing.T) {
	for _, c := range []struct {
		path    string
		want    Method
		command string
	}{
		{`C:\Users\ada\scoop\apps\reya-browser\current\reya-browser.exe`, MethodScoop, "scoop update reya-browser"},
		{`C:\Users\ada\scoop\shims\reya-browser.exe`, MethodScoop, "scoop update reya-browser"},
		{`C:\Users\ada\AppData\Local\Microsoft\WinGet\Packages\Reya.Browser_Microsoft.Winget.Source_8wekyb3d8bbwe\reya-browser.exe`, MethodWinget, "winget upgrade --id Reya.Browser"},
		{`C:\Users\ada\AppData\Local\Microsoft\WinGet\Links\reya-browser.exe`, MethodWinget, "winget upgrade reya-browser"},
		{`C:\ProgramData\chocolatey\bin\reya-browser.exe`, MethodChoco, "choco upgrade reya-browser"},
		{`C:\ProgramData\chocolatey\lib\reya-browser\tools\reya-browser.exe`, MethodChoco, "choco upgrade reya-browser"},
		{`C:\Users\ada\AppData\Local\Programs\reya-browser\reya-browser.exe`, MethodRelease, ""},
		// Unix paths with the same words are not Windows installs.
		{"/home/ada/scoop/apps/reya-browser/reya-browser", MethodRelease, ""},
		{"/opt/chocolatey/reya-browser", MethodRelease, ""},
	} {
		in := Detect(Probe{Path: c.path, Version: "0.2.0"})
		if in.Method != c.want || in.Command != c.command {
			t.Errorf("%s: %s %q, want %s %q", c.path, in.Method, in.Command, c.want, c.command)
		}
	}
}

// withRenameAside runs the test's Replace the Windows way: the running binary is renamed
// aside instead of replaced.
func withRenameAside(t *testing.T) {
	old := renameAside
	renameAside = true
	t.Cleanup(func() { renameAside = old })
}

func fakeCheck(out string, err error) func(context.Context, string) (string, error) {
	return func(context.Context, string) (string, error) { return out, err }
}

func TestReplaceRenameAside(t *testing.T) {
	withRenameAside(t)
	dir := t.TempDir()
	bin := writeBinary(t, dir, "old binary")
	// An .old from an earlier update is replaced.
	if err := os.WriteFile(bin+".old", []byte("older"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive := writeArchive(t, entry{name: binaryName, body: "new binary"})
	res, err := Replace(context.Background(), archive, bin, Options{Check: fakeCheck("reya-browser 0.2.0", nil)})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(bin); string(b) != "new binary" {
		t.Errorf("binary = %q", b)
	}
	if b, _ := os.ReadFile(res.Old); string(b) != "old binary" {
		t.Errorf("old = %q", b)
	}
	noTemps(t, dir)
}

func TestReplaceRenameAsideRollsBack(t *testing.T) {
	withRenameAside(t)
	dir := t.TempDir()
	bin := writeBinary(t, dir, "old binary")
	archive := writeArchive(t, entry{name: binaryName, body: "new binary"})
	_, err := Replace(context.Background(), archive, bin, Options{Check: fakeCheck("", errors.New("crashed"))})
	var rb *RolledBackError
	if !errors.As(err, &rb) || rb.RestoreErr != nil {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(bin); string(b) != "old binary" {
		t.Errorf("not rolled back: %q", b)
	}
	if b, _ := os.ReadFile(bin + ".old"); string(b) != "old binary" {
		t.Errorf(".old = %q", b)
	}
	noTemps(t, dir)
}

// swapAside puts the previous binary back when the new one cannot be moved in, and moves a
// stuck .old out of the way for CleanupOld.
func TestSwapAside(t *testing.T) {
	dir := t.TempDir()
	bin := writeBinary(t, dir, "old binary")
	if err := swapAside(filepath.Join(dir, "missing"), bin, bin+".old"); err == nil || !strings.Contains(err.Error(), "the previous binary is back") {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(bin); string(b) != "old binary" {
		t.Errorf("binary = %q", b)
	}
	// An .old that cannot be replaced (here a non-empty directory) is moved aside first.
	if err := os.MkdirAll(filepath.Join(bin+".old", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(dir, tempPrefix+"new-1")
	if err := os.WriteFile(tmp, []byte("new binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := swapAside(tmp, bin, bin+".old"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(bin); string(b) != "new binary" {
		t.Errorf("binary = %q", b)
	}
	if b, _ := os.ReadFile(bin + ".old"); string(b) != "old binary" {
		t.Errorf(".old = %q", b)
	}
	if m, _ := filepath.Glob(filepath.Join(dir, asidePrefix+"*")); len(m) != 1 {
		t.Errorf("aside: %v", m)
	}
}

func TestCleanupOld(t *testing.T) {
	withRenameAside(t)
	dir := t.TempDir()
	bin := writeBinary(t, dir, "x")
	aside := filepath.Join(dir, asidePrefix+"1")
	for _, p := range []string{aside, bin + ".old"} {
		if err := os.WriteFile(p, []byte("y"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// While an update holds the lock, nothing is touched.
	unlock, err := Lock(bin)
	if err != nil {
		t.Fatal(err)
	}
	CleanupOld(bin)
	if _, err := os.Stat(aside); err != nil {
		t.Error("removed during an update")
	}
	unlock()
	CleanupOld(bin)
	if _, err := os.Stat(aside); err == nil {
		t.Error("the moved-aside binary is still there")
	}
	if _, err := os.Stat(bin + ".old"); err != nil {
		t.Error("the kept .old was removed")
	}
}
