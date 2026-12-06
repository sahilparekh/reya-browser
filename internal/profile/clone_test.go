package profile

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

func TestCloneCopiesLoginsAndSkipsCaches(t *testing.T) {
	unixLocks(t)
	s, _ := newStore(t)
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return created }
	if _, err := s.Create("work", CreateOptions{FingerprintID: "fp_src", Notes: "n"}); err != nil {
		t.Fatal(err)
	}
	b, err := s.Acquire("work", "s_aaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	if err := b.update(func(m *Meta) {
		m.Domains = []DomainState{{Domain: "app.test", State: StateLive}}
		m.LastSession = "s_aaaaaa"
	}); err != nil {
		t.Fatal(err)
	}
	b.Release()

	ud := filepath.Join(s.Root(), "work", UserDataDir)
	keep := []string{"Local State", "Default/Cookies", "Default/Preferences", "Default/Local Storage/leveldb/000003.log"}
	for _, f := range keep {
		writeFile(t, filepath.Join(ud, f), "data:"+f)
	}
	skip := []string{
		"Default/Cache/data_0", "Default/Code Cache/js/x", "GPUCache/x", "ShaderCache/x", "GrShaderCache/x",
		"DawnWebGPUCache/x", "DawnGraphiteCache/x", "Crashpad/settings.dat", "RunningChromeVersion", "DevToolsActivePort",
	}
	for _, f := range skip {
		writeFile(t, filepath.Join(ud, f), "junk")
	}
	host, _ := os.Hostname()
	permtest.Symlink(t, host+"-999999", filepath.Join(ud, "SingletonLock"))
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret"), "outside")
	permtest.Symlink(t, filepath.Join(outside, "secret"), filepath.Join(ud, "Default", "link"))

	later := created.Add(48 * time.Hour)
	s.now = func() time.Time { return later }
	i, err := s.Clone("work", "Work2", CloneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if i.Name != "work2" || !i.CreatedAt.Equal(later) || i.FingerprintID != "fp_src" || len(i.Domains) != 1 {
		t.Fatalf("clone info = %+v", i)
	}
	cud := filepath.Join(s.Root(), "work2", UserDataDir)
	for _, f := range keep {
		got, err := os.ReadFile(filepath.Join(cud, f))
		if err != nil || string(got) != "data:"+f {
			t.Errorf("%s: %q, %v", f, got, err)
		}
	}
	for _, f := range append(skip, "SingletonLock", "Default/link") {
		if present(t, filepath.Join(cud, f)) {
			t.Errorf("%s was copied", f)
		}
	}
	if present(t, filepath.Join(s.Root(), "work2", cloningMarker)) {
		t.Error("the clone is still marked unfinished")
	}
	m, _ := s.Meta("work2")
	if m.LastSession != "" {
		t.Errorf("clone kept the last session: %+v", m)
	}

	n, err := s.Clone("work", "work3", CloneOptions{Fingerprint: FingerprintNew, NewFingerprint: func() string { return "fp_new" }})
	if err != nil || n.FingerprintID != "fp_new" {
		t.Fatalf("clone with new fingerprint: %+v, %v", n, err)
	}
	_, err = s.Clone("work", "work2", CloneOptions{})
	wantCode(t, err, CodeExists)
	_, err = s.Clone("work", "work4", CloneOptions{Fingerprint: "other"})
	wantCode(t, err, CodeOptionInvalid)
	_, err = s.Clone("missing", "work5", CloneOptions{})
	wantCode(t, err, CodeNotFound)
	if present(t, filepath.Join(s.Root(), "work4")) || present(t, filepath.Join(s.Root(), "work5")) {
		t.Error("a failed clone left a directory")
	}
	// The source's stale lock (dead pid on this host) was cleared, the source kept its data.
	if present(t, filepath.Join(ud, "SingletonLock")) {
		t.Error("the source's stale lock was kept")
	}
	if !present(t, filepath.Join(ud, "Default", "Cache", "data_0")) {
		t.Error("the source lost its cache")
	}
}

func TestUnfinishedClonesAreSweptAtOpen(t *testing.T) {
	s, _ := newStore(t)
	writeFile(t, filepath.Join(s.Root(), "stale", cloningMarker), "")
	writeFile(t, filepath.Join(s.Root(), "stale", UserDataDir, "x"), "x")
	writeFile(t, filepath.Join(s.Root(), "busy", cloningMarker), "")
	lock, _, err := TryLock(filepath.Join(s.Root(), "busy", LockFile))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	mustCreate(t, s, "kept")

	if _, err := Open(Options{Root: s.Root()}); err != nil {
		t.Fatal(err)
	}
	if present(t, filepath.Join(s.Root(), "stale")) {
		t.Error("an unfinished, unlocked clone was kept")
	}
	if !present(t, filepath.Join(s.Root(), "busy")) || !present(t, filepath.Join(s.Root(), "kept")) {
		t.Error("a clone in progress or a complete profile was removed")
	}
}

// State files named by the caller go with the data into the copy; others stay behind.
func TestCloneCarriesNamedState(t *testing.T) {
	unixLocks(t)
	s, _ := newStore(t)
	if _, err := s.Create("work", CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	b, err := s.Acquire("work", "s_aaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"secret-sites.json": `{"sites":1}`, "other-state.json": "x"} {
		if err := b.WriteState(name, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	b.Release()
	if _, err := s.Clone("work", "copy", CloneOptions{CarryState: []string{"secret-sites.json", "scripted-sites.json"}}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(s.Root(), "copy", "secret-sites.json"))
	if err != nil || string(got) != `{"sites":1}` {
		t.Errorf("carried state = %q, %v", got, err)
	}
	if m := permtest.Perm(t, filepath.Join(s.Root(), "copy", "secret-sites.json")); m != 0o600 {
		t.Errorf("carried state mode %v", m)
	}
	if _, err := os.Stat(filepath.Join(s.Root(), "copy", "other-state.json")); !os.IsNotExist(err) {
		t.Errorf("a state file not named was copied: %v", err)
	}
	if _, err := s.Clone("work", "bad", CloneOptions{CarryState: []string{"../x"}}); err == nil {
		t.Error("a state name with a path was accepted")
	}
}
