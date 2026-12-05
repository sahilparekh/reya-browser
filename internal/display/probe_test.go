//go:build unix

package display

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestXvfbVersionAndFind(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "Xvfb")
	// What Xvfb -version prints (on stderr).
	body := "#!/bin/sh\necho '' >&2\necho 'X.Org X Server 1.21.1.11' >&2\necho 'X Protocol Version 11, Revision 0' >&2\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	if v := XvfbVersion(context.Background(), script); v != "1.21.1.11" {
		t.Errorf("version %q", v)
	}
	other := filepath.Join(dir, "other")
	os.WriteFile(other, []byte("#!/bin/sh\necho 'Xvfb from elsewhere 7'\n"), 0o755)
	if v := XvfbVersion(context.Background(), other); v != "Xvfb from elsewhere 7" {
		t.Errorf("fallback version %q", v)
	}
	t.Setenv("PATH", dir)
	p, err := FindXvfb("")
	if err != nil {
		t.Fatal(err)
	}
	if real, _ := filepath.EvalSymlinks(script); p != real {
		t.Errorf("found %q, want %q", p, real)
	}
	if _, err := FindXvfb(filepath.Join(dir, "missing")); err == nil {
		t.Error("a missing Xvfb was found")
	}
	os.WriteFile(filepath.Join(dir, "plain"), []byte("x"), 0o644)
	if _, err := FindXvfb(filepath.Join(dir, "plain")); err == nil {
		t.Error("a file that cannot run was accepted")
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := FindXvfb(""); err == nil {
		t.Error("Xvfb found in an empty PATH")
	}
}
