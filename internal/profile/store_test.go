package profile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCreateValidatesAndRefusesDuplicates(t *testing.T) {
	s, _ := newStore(t)
	i := mustCreate(t, s, "Work")
	if i.Name != "work" || i.Engine != "chrome" || i.Keychain != KeychainMock || i.InUseBy != "" {
		t.Fatalf("info = %+v", i)
	}
	_, err := s.Create("work", CreateOptions{})
	wantCode(t, err, CodeExists)
	_, err = s.Create("WORK", CreateOptions{})
	wantCode(t, err, CodeExists)
	for _, bad := range []string{"a/b", "ephemeral", strings.Repeat("x", 65), "../up"} {
		_, err := s.Create(bad, CreateOptions{})
		wantCode(t, err, CodeNameInvalid)
	}
	_, err = s.Create("x", CreateOptions{Engine: "firefox"})
	wantCode(t, err, CodeOptionInvalid)
	_, err = s.Create("y", CreateOptions{Keychain: "os"})
	wantCode(t, err, CodeOptionInvalid)

	// Nothing was created outside the root, and nothing for the refused names.
	entries, _ := os.ReadDir(s.Root())
	if len(entries) != 1 || entries[0].Name() != "work" {
		t.Fatalf("root holds %v", entries)
	}
	dir := filepath.Join(s.Root(), "work")
	for path, mode := range map[string]os.FileMode{
		dir: 0o700, filepath.Join(dir, UserDataDir): 0o700, filepath.Join(dir, MetaFile): 0o600,
	} {
		fi, err := os.Stat(path)
		if err != nil || fi.Mode().Perm() != mode {
			t.Errorf("%s: %v, mode %v; want %v", path, err, fi.Mode().Perm(), mode)
		}
	}
}

func TestConcurrentCreateHasOneWinner(t *testing.T) {
	s, _ := newStore(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Create("race", CreateOptions{}); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d creates succeeded, want 1", wins)
	}
}

func TestListAndGet(t *testing.T) {
	s, _ := newStore(t)
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	if _, err := s.Create("work", CreateOptions{FingerprintID: "fp_1", Notes: "main", Keychain: KeychainReal}); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, s, "alpha")
	writeFile(t, filepath.Join(s.Root(), "work", UserDataDir, "Default", "Cookies"), strings.Repeat("c", 1000))

	// Things that are not profiles are left out: dot directories, invalid names, files,
	// symlinks and unfinished clones.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(s.Root(), "linked")); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{".hidden", "Bad.Name"} {
		if err := os.Mkdir(filepath.Join(s.Root(), d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(s.Root(), "plainfile"), "x")
	writeFile(t, filepath.Join(s.Root(), "half", cloningMarker), "")
	lock, _, err := TryLock(filepath.Join(s.Root(), "half", LockFile))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()

	list, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Name != "alpha" || list[1].Name != "work" {
		t.Fatalf("list = %+v", list)
	}
	w := list[1]
	if w.SizeBytes != nil {
		t.Errorf("List computed a size: %d", *w.SizeBytes)
	}
	if !w.CreatedAt.Equal(now) || w.FingerprintID != "fp_1" || w.Notes != "main" || w.Keychain != KeychainReal || w.Domains == nil {
		t.Errorf("work = %+v", w)
	}
	g, err := s.Get("Work")
	if err != nil {
		t.Fatal(err)
	}
	if g.SizeBytes == nil || *g.SizeBytes < 1000 {
		t.Errorf("Get size = %v", g.SizeBytes)
	}
	raw, _ := json.Marshal(g)
	for _, key := range []string{`"name"`, `"created_at"`, `"engine"`, `"keychain"`, `"domains"`, `"notes"`, `"size_bytes"`} {
		if !strings.Contains(string(raw), key) {
			t.Errorf("JSON lacks %s: %s", key, raw)
		}
	}
	_, err = s.Get("half")
	wantCode(t, err, CodeNotFound)
	_, err = s.Get("nope")
	wantCode(t, err, CodeNotFound)
	_, err = s.Get("linked")
	wantCode(t, err, CodePathRefused)
}

func TestRenameAndDelete(t *testing.T) {
	s, _ := newStore(t)
	mustCreate(t, s, "work")
	mustCreate(t, s, "other")
	writeFile(t, filepath.Join(s.Root(), "work", UserDataDir, "Default", "Cookies"), strings.Repeat("c", 4096))

	_, err := s.Rename("work", "other")
	wantCode(t, err, CodeExists)
	_, err = s.Rename("work", "../evil")
	wantCode(t, err, CodeNameInvalid)
	i, err := s.Rename("work", "job")
	if err != nil {
		t.Fatal(err)
	}
	if i.Name != "job" || present(t, filepath.Join(s.Root(), "work")) {
		t.Fatalf("rename: %+v", i)
	}
	m, err := s.Meta("job")
	if err != nil || m.Name != "job" {
		t.Fatalf("meta after rename: %+v, %v", m, err)
	}

	_, err = s.Delete("job", DeleteOptions{})
	wantCode(t, err, CodeConfirmRequired)
	if !present(t, filepath.Join(s.Root(), "job")) {
		t.Fatal("deleted without confirmation")
	}
	res, err := s.Delete("job", DeleteOptions{Confirm: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != "job" || res.BytesFreed < 4096 || present(t, filepath.Join(s.Root(), "job")) {
		t.Fatalf("delete: %+v", res)
	}
	_, err = s.Delete("job", DeleteOptions{Confirm: true})
	wantCode(t, err, CodeNotFound)
	if !present(t, filepath.Join(s.Root(), "other")) {
		t.Fatal("the other profile went away")
	}
}

func TestOneBindingPerProfile(t *testing.T) {
	s, _ := newStore(t)
	mustCreate(t, s, "work")
	b, err := s.Acquire("work", "s_aaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Acquire("work", "s_bbbbbb")
	wantCode(t, err, CodeInUse)
	if !strings.Contains(err.Error(), "s_aaaaaa") {
		t.Errorf("error does not name the holder: %v", err)
	}
	if got := s.InUseBy("work"); got != "s_aaaaaa" {
		t.Errorf("InUseBy = %q", got)
	}

	// A second store on the same root stands for a second daemon: the flock stops it.
	s2, err := Open(Options{Root: s.Root()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s2.Acquire("work", "s_cccccc")
	wantCode(t, err, CodeInUse)
	if !strings.Contains(err.Error(), "another Reya Browser process") || !strings.Contains(err.Error(), "pid") {
		t.Errorf("error = %v", err)
	}
	if got := s2.InUseBy("work"); !strings.HasPrefix(got, "pid ") {
		t.Errorf("second store InUseBy = %q", got)
	}

	// Live profiles cannot be renamed, cloned or deleted.
	_, err = s.Rename("work", "job")
	wantCode(t, err, CodeInUse)
	_, err = s.Clone("work", "copy", CloneOptions{})
	wantCode(t, err, CodeInUse)
	_, err = s.Delete("work", DeleteOptions{Confirm: true})
	wantCode(t, err, CodeInUse)
	_, err = s2.Delete("work", DeleteOptions{Confirm: true})
	wantCode(t, err, CodeInUse)

	b.Release()
	b.Release() // idempotent
	if got := s.InUseBy("work"); got != "" {
		t.Errorf("InUseBy after release = %q", got)
	}
	b2, err := s2.Acquire("work", "s_cccccc")
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	b2.Release()
}

func TestSymlinksAreRefused(t *testing.T) {
	s, _ := newStore(t)
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "keep"), "precious")

	// A profile directory that is a symlink.
	if err := os.Symlink(outside, filepath.Join(s.Root(), "linked")); err != nil {
		t.Fatal(err)
	}
	_, err := s.Acquire("linked", "s_aaaaaa")
	wantCode(t, err, CodePathRefused)
	_, err = s.Delete("linked", DeleteOptions{Confirm: true})
	wantCode(t, err, CodePathRefused)
	_, err = s.Rename("linked", "x")
	wantCode(t, err, CodePathRefused)

	// A user-data directory that is a symlink.
	mustCreate(t, s, "work")
	ud := filepath.Join(s.Root(), "work", UserDataDir)
	if err := os.Remove(ud); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, ud); err != nil {
		t.Fatal(err)
	}
	_, err = s.Acquire("work", "s_aaaaaa")
	wantCode(t, err, CodePathRefused)

	// A metadata file that is a symlink.
	mustCreate(t, s, "meta")
	mf := filepath.Join(s.Root(), "meta", MetaFile)
	_ = os.Remove(mf)
	if err := os.Symlink(filepath.Join(outside, "keep"), mf); err != nil {
		t.Fatal(err)
	}
	_, err = s.Get("meta")
	wantCode(t, err, CodeMetadataInvalid)

	// A lock file that is a symlink.
	mustCreate(t, s, "locky")
	if err := os.Symlink(filepath.Join(outside, "keep"), filepath.Join(s.Root(), "locky", LockFile)); err != nil {
		t.Fatal(err)
	}
	_, err = s.Acquire("locky", "s_aaaaaa")
	wantCode(t, err, CodeIO)

	if b, err := os.ReadFile(filepath.Join(outside, "keep")); err != nil || string(b) != "precious" {
		t.Fatalf("the outside file changed: %q, %v", b, err)
	}

	// The root itself may not be a symlink.
	link := filepath.Join(t.TempDir(), "rootlink")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	_, err = Open(Options{Root: link})
	wantCode(t, err, CodePathRefused)
}

func TestOpenRefusesWideRoots(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	for _, root := range []string{"", "relative/dir", home, "/"} {
		if _, err := Open(Options{Root: root}); err == nil {
			t.Errorf("Open(%q) succeeded", root)
		}
	}
}

func TestRemoveOwnedDirGuards(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "s_abcdef")
	writeFile(t, filepath.Join(child, "user-data", "x"), "x")
	deep := filepath.Join(root, "a", "b")
	writeFile(t, filepath.Join(deep, "x"), "x")
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "keep"), "x")
	link := filepath.Join(root, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{root, deep, link, outside, "/", filepath.Join(root, "..")} {
		if err := RemoveOwnedDir(bad, root); err == nil {
			t.Errorf("RemoveOwnedDir(%q) succeeded", bad)
		}
	}
	if !present(t, filepath.Join(outside, "keep")) || !present(t, deep) {
		t.Fatal("a guarded directory was removed")
	}
	if err := RemoveOwnedDir(child, root); err != nil || present(t, child) {
		t.Fatalf("RemoveOwnedDir(child) = %v", err)
	}
}

func TestEngineChecks(t *testing.T) {
	m := Meta{Name: "work", Engine: "chrome", EngineVersion: "131.0.6778.85"}
	cases := []struct {
		engine, version string
		force           bool
		want            string
	}{
		{"chrome", "129.0.1.2", false, string(CodeVersionDowngrade)},
		{"chrome", "Chrome/129.0.1.2", false, string(CodeVersionDowngrade)},
		{"chrome", "131.0.1", false, ""},
		{"chrome", "140.0.1", false, ""},
		{"chrome", "", false, ""},
		{"cloak", "131.0", false, string(CodeEngineMismatch)},
		{"cloak", "131.0", true, ""},
		{"cloak", "129.0", true, string(CodeVersionDowngrade)},
	}
	for _, c := range cases {
		err := CheckEngine(m, c.engine, c.version, c.force)
		if got := string(codeOf(err)); got != c.want {
			t.Errorf("CheckEngine(%s %s force=%v) = %v, want %q", c.engine, c.version, c.force, err, c.want)
		}
	}
	if Major("HeadlessChrome/140.0.7339.80") != 140 || Major("") != 0 || Major("x") != 0 {
		t.Error("Major")
	}
}

func TestRecordLaunchKeepsHighestVersion(t *testing.T) {
	s, _ := newStore(t)
	mustCreate(t, s, "work")
	b, err := s.Acquire("work", "s_aaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Release()
	for _, v := range []string{"Chrome/131.0.1", "Chrome/140.0.2", "Chrome/135.0.1"} {
		if err := b.RecordLaunch("chrome", v, "s_aaaaaa"); err != nil {
			t.Fatal(err)
		}
	}
	m, _ := b.Meta()
	if m.EngineVersion != "140.0.2" || m.LastSession != "s_aaaaaa" || m.LastUsedAt.IsZero() {
		t.Fatalf("meta = %+v", m)
	}
}

func TestMetadataFromNewerVersionIsRefused(t *testing.T) {
	s, _ := newStore(t)
	mustCreate(t, s, "work")
	writeFile(t, filepath.Join(s.Root(), "work", MetaFile), `{"schema": 99, "name": "work"}`)
	_, err := s.Get("work")
	wantCode(t, err, CodeMetadataInvalid)
	// A directory moved in by hand, without metadata, is still usable.
	if err := os.Remove(filepath.Join(s.Root(), "work", MetaFile)); err != nil {
		t.Fatal(err)
	}
	i, err := s.Get("work")
	if err != nil || i.Keychain != KeychainMock {
		t.Fatalf("Get without metadata = %+v, %v", i, err)
	}
}
