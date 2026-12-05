package tabs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

// The Windows rule (a path must be spelled inside a root before anything is resolved), run on
// every OS by switching it on.
func TestUploadLexicalRootCheck(t *testing.T) {
	old := lexicalRootCheck
	lexicalRootCheck = true
	t.Cleanup(func() { lexicalRootCheck = old })

	base := t.TempDir()
	root := filepath.Join(base, "root")
	sibling := filepath.Join(base, "sibling")
	for _, d := range []string{root, sibling} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	in := filepath.Join(root, "doc.txt")
	if err := os.WriteFile(in, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(sibling, "into-root.txt")
	permtest.Symlink(t, in, link)
	pol := UploadPolicy{Roots: []string{root}}

	if _, err := pol.Check(in); err != nil {
		t.Errorf("file spelled inside the root: %v", err)
	}
	for _, p := range []string{link, filepath.Join(sibling, "missing.txt"), root, filepath.Join(root, "..", "sibling", "x")} {
		if _, err := pol.Check(p); code(err) != CodeUploadPathNotAllowed {
			t.Errorf("%s: %v, want %s", p, err, CodeUploadPathNotAllowed)
		}
	}
}
