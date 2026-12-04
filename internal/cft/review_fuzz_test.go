package cft

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// FuzzReviewMissingLibraries feeds hostile ELF files to the dependency
// walker. It must never panic or hang. Library lookups are confined to an
// empty directory.
func FuzzReviewMissingLibraries(f *testing.F) {
	dir := f.TempDir()
	for i, seed := range []struct {
		machine uint16
		needed  []string
		runpath string
	}{
		{62, []string{"libA.so"}, "$ORIGIN/lib"},
		{183, nil, ""},
		{62, []string{"libA.so", "libB.so", "libC.so"}, "${ORIGIN}:/nonexistent"},
	} {
		p := filepath.Join(dir, "seed"+string(rune('0'+i)))
		writeELF(f, p, seed.machine, seed.needed, seed.runpath)
		b, err := os.ReadFile(p)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
		// 32-bit and big-endian ident variants of the same bytes.
		b32 := append([]byte(nil), b...)
		b32[4] = 1
		f.Add(b32)
		bbe := append([]byte(nil), b...)
		bbe[5] = 2
		f.Add(bbe)
	}
	f.Add([]byte("\x7fELF"))
	f.Fuzz(func(t *testing.T, b []byte) {
		d := t.TempDir()
		bin := filepath.Join(d, "chrome")
		if err := os.WriteFile(bin, b, 0o755); err != nil {
			t.Fatal(err)
		}
		_, _ = MissingLibraries(bin, filepath.Join(d, "nolibs"))
	})
}

// FuzzReviewExtract feeds arbitrary bytes to the archive planner and
// extractor. Whatever it accepts must stay inside the destination.
func FuzzReviewExtract(f *testing.F) {
	f.Add(buildZip(f, []zent{{name: "a/"}, {name: "a/b", body: "x", mode: 0o755}, {name: "a/l", target: "b"}}))
	f.Add(buildZip(f, []zent{{name: "l", target: "../x"}}))
	f.Add(buildZip(f, []zent{{name: "d/", body: ""}, {name: "d/x", body: "hello world hello world"}}))
	f.Fuzz(func(t *testing.T, z []byte) {
		base := t.TempDir()
		src := filepath.Join(base, "a.zip")
		if err := os.WriteFile(src, z, 0o600); err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(base, "root", "dest")
		if err := os.MkdirAll(dest, 0o700); err != nil {
			t.Fatal(err)
		}
		m := &Manager{limits: Limits{MaxEntries: 64, MaxTotal: 1 << 20, MaxEntry: 1 << 20}.withDefaults(), platform: PlatformLinux64}
		if m.extract(context.Background(), Release{Version: "1.2.3.4"}, src, dest) != nil {
			return
		}
		ents, _ := os.ReadDir(filepath.Join(base, "root"))
		if len(ents) != 1 {
			t.Fatalf("extraction wrote beside the destination: %d entries", len(ents))
		}
		root, _ := filepath.EvalSymlinks(dest)
		filepath.Walk(dest, func(p string, fi os.FileInfo, err error) error {
			if err != nil || fi.Mode()&os.ModeSymlink == 0 {
				return nil
			}
			real, err := filepath.EvalSymlinks(p)
			if err != nil {
				return nil
			}
			if rel, err := filepath.Rel(root, real); err != nil || !filepath.IsLocal(rel) && rel != "." {
				t.Fatalf("symlink %s resolves to %s", p, real)
			}
			return nil
		})
	})
}
