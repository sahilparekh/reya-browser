package stealth

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// derive, save, load, save: the file is byte-for-byte stable, private, and
// written without leftovers.
func TestPersonaRoundTrip(t *testing.T) {
	dir := t.TempDir()
	p := derive(t, macHost, DeriveOptions{Seed: 99, Geo: berlinGe, ChromeMajor: 158})
	p.Proxy = &ProxyRecord{Name: "res-de", ExitIP: "203.0.113.7", CheckedAt: testNow}
	if err := SavePersona(dir, p); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(PersonaPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	q, err := LoadPersona(dir)
	if err != nil {
		t.Fatal(err)
	}
	if mustMarshal(t, q) != mustMarshal(t, p) {
		t.Errorf("loaded persona differs:\n%s\n%s", mustMarshal(t, q), mustMarshal(t, p))
	}
	if err := SavePersona(dir, q); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(PersonaPath(dir))
	if !bytes.Equal(first, second) {
		t.Errorf("save is not stable:\n%s\n%s", first, second)
	}
	if !bytes.HasPrefix(first, []byte("{\n  \"version\": 1,")) || !bytes.HasSuffix(first, []byte("}\n")) {
		t.Errorf("file layout:\n%s", first)
	}
	if runtime.GOOS != "windows" {
		fi, _ := os.Stat(PersonaPath(dir))
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("mode %v", fi.Mode())
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("leftover files: %v", entries)
	}
}

// Fields written by a newer version survive a load and save; the output
// stays stable.
func TestPersonaKeepsUnknownFields(t *testing.T) {
	dir := t.TempDir()
	p := derive(t, linuxPC, DeriveOptions{Seed: 4})
	raw := mustMarshal(t, p)
	raw = raw[:len(raw)-1] + `,"cloak":{"seed":48213,"platform":"macos"},"aaa_future":[1,2,{"x":null}]}`
	if err := os.WriteFile(PersonaPath(dir), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	q, err := LoadPersona(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := SavePersona(dir, q); err != nil {
		t.Fatal(err)
	}
	out, _ := os.ReadFile(PersonaPath(dir))
	if !strings.Contains(string(out), `"cloak": {`) || !strings.Contains(string(out), `"seed": 48213`) ||
		!strings.Contains(string(out), `"aaa_future": [`) {
		t.Fatalf("unknown fields lost:\n%s", out)
	}
	// Known fields first, unknown after them, sorted.
	if strings.Index(string(out), `"input"`) > strings.Index(string(out), `"aaa_future"`) ||
		strings.Index(string(out), `"aaa_future"`) > strings.Index(string(out), `"cloak"`) {
		t.Errorf("field order:\n%s", out)
	}
	r, _ := LoadPersona(dir)
	_ = SavePersona(dir, r)
	again, _ := os.ReadFile(PersonaPath(dir))
	if !bytes.Equal(out, again) {
		t.Error("not stable with unknown fields")
	}
}

func TestLoadPersonaMissing(t *testing.T) {
	_, err := LoadPersona(t.TempDir())
	if !errors.Is(err, ErrNoPersona) || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%v", err)
	}
}

// Corrupt, newer, inconsistent or oversized files are refused with a clear
// error and left exactly as they were.
func TestLoadPersonaRefusesBadFiles(t *testing.T) {
	good := mustMarshal(t, derive(t, linuxPC, DeriveOptions{Seed: 4}))
	cases := map[string]struct{ content, want string }{
		"not json":   {`{"version": 1, "engine": `, "not a JSON object"},
		"array":      {`[1,2]`, "not a JSON object"},
		"null":       {`null`, "not a JSON object"},
		"no version": {`{"engine":"chrome"}`, "version"},
		"newer":      {strings.Replace(good, `"version":1`, `"version":7`, 1), "newer version"},
		"bad type":   {strings.Replace(good, `"engine":"chrome"`, `"engine":5`, 1), "cannot use"},
		"invalid":    {strings.Replace(good, `"geo_policy":"warn"`, `"geo_policy":"never"`, 1), "geo_policy"},
		"huge":       {`{"version":1,"x":"` + strings.Repeat("a", maxPersonaBytes) + `"}`, "larger than"},
	}
	for name, c := range cases {
		dir := t.TempDir()
		if err := os.WriteFile(PersonaPath(dir), []byte(c.content), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadPersona(dir)
		if action.CodeOf(err) != CodePersonaInvalid || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
		after, _ := os.ReadFile(PersonaPath(dir))
		if string(after) != c.content {
			t.Errorf("%s: file changed", name)
		}
		if _, _, err := LoadOrDerive(dir, linuxPC, DeriveOptions{}); err == nil {
			t.Errorf("%s: LoadOrDerive replaced a corrupt file", name)
		}
	}
}

func TestPersonaPathsRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	p := derive(t, linuxPC, DeriveOptions{Seed: 4})
	root := t.TempDir()
	realDir := filepath.Join(root, "realDir")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := SavePersona(realDir, p); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPersona(link); action.CodeOf(err) != CodePersonaIO {
		t.Errorf("symlinked dir: %v", err)
	}
	if err := SavePersona(link, p); action.CodeOf(err) != CodePersonaIO {
		t.Errorf("save into symlinked dir: %v", err)
	}
	fileLink := t.TempDir()
	if err := os.Symlink(PersonaPath(realDir), PersonaPath(fileLink)); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPersona(fileLink); action.CodeOf(err) != CodePersonaInvalid {
		t.Errorf("symlinked file: %v", err)
	}
	// Saving replaces the link itself, never the file it points to.
	before, _ := os.ReadFile(PersonaPath(realDir))
	q := derive(t, linuxPC, DeriveOptions{Seed: 5})
	if err := SavePersona(fileLink, q); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(PersonaPath(realDir))
	if !bytes.Equal(before, after) {
		t.Error("save followed a symlink")
	}
	if _, err := LoadPersona("relative/dir"); action.CodeOf(err) != CodePersonaIO {
		t.Errorf("relative: %v", err)
	}
	if _, err := LoadPersona(filepath.Join(root, "missing")); !errors.Is(err, ErrNoPersona) {
		t.Errorf("missing dir: %v", err)
	}
	if err := SavePersona(realDir, &Persona{}); action.CodeOf(err) != CodePersonaInvalid {
		t.Errorf("invalid persona saved: %v", err)
	}
}

// Saving creates a missing profile directory, private, and clears temporary
// files an interrupted save left behind.
func TestSavePersonaCreatesDirAndClearsTemps(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "profile")
	if _, err := LoadPersona(dir); !errors.Is(err, ErrNoPersona) {
		t.Fatalf("missing dir: %v", err)
	}
	p := derive(t, linuxPC, DeriveOptions{Seed: 4})
	if err := SavePersona(dir, p); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %v", fi.Mode().Perm())
	}
	stale := filepath.Join(dir, "."+PersonaFile+".tmp-123")
	other := filepath.Join(dir, "keep.tmp-1")
	for _, f := range []string{stale, other} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := SavePersona(dir, p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stale temporary file kept: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("unrelated file removed: %v", err)
	}
	if err := SavePersona(filepath.Join(t.TempDir(), "a", "b"), p); action.CodeOf(err) != CodePersonaIO {
		t.Errorf("missing parent: %v", err)
	}
}

func TestLoadOrDerive(t *testing.T) {
	dir := t.TempDir()
	p, created, err := LoadOrDerive(dir, macHost, DeriveOptions{Seed: 12, Geo: berlinGe, Now: testNow})
	if err != nil || !created {
		t.Fatalf("%v %v", created, err)
	}
	// A second call loads the stored persona; different options do not
	// re-derive it.
	q, created, err := LoadOrDerive(dir, macHost, DeriveOptions{Seed: 13, Now: testNow})
	if err != nil || created || mustMarshal(t, q) != mustMarshal(t, p) {
		t.Fatalf("%v %v", created, err)
	}
}
