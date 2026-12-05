package profile

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/proc"
	"github.com/sahilparekh/reya-browser/internal/proc/fakechrome"
)

// deadPID returns the pid of a process that has exited and been reaped.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

// singleton writes the browser's lock files into dir, the lock naming host-pid.
func singleton(t *testing.T, dir, host string, pid int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fmt.Sprintf("%s-%d", host, pid), filepath.Join(dir, proc.LockFileName)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "sock"), filepath.Join(dir, proc.SocketFileName)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("12345", filepath.Join(dir, proc.CookieFileName)); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, proc.VersionFileName), "140.0.0.0")
}

func lockFilesLeft(t *testing.T, dir string) []string {
	t.Helper()
	var left []string
	for _, f := range proc.LockFiles {
		if present(t, filepath.Join(dir, f)) {
			left = append(left, f)
		}
	}
	return left
}

func TestPrepareClearsLocksOfADeadBrowser(t *testing.T) {
	s, bus := newStore(t)
	sub := bus.Subscribe(events.Filter{Session: events.AllSessions}, 64)
	defer sub.Close()
	mustCreate(t, s, "work")
	b, err := s.Acquire("work", "s_aaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Release()
	host, _ := os.Hostname()
	singleton(t, b.UserDataDir(), host, deadPID(t))
	res, err := b.Prepare(PrepareOptions{Session: "s_aaaaaa"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.LocksCleared) != 4 || len(lockFilesLeft(t, b.UserDataDir())) != 0 {
		t.Fatalf("cleared %v, left %v", res.LocksCleared, lockFilesLeft(t, b.UserDataDir()))
	}
	d := waitEvent(t, sub, EventLocksCleared)
	if d["profile"] != "work" {
		t.Fatalf("event = %v", d)
	}
	// The socket's target was not followed.
}

func TestClearStaleSingleton(t *testing.T) {
	host, _ := os.Hostname()

	t.Run("pid reused by another program", func(t *testing.T) {
		dir := t.TempDir()
		singleton(t, dir, host, os.Getpid())
		if _, err := ClearStaleSingleton(dir, true); err != nil {
			t.Fatal(err)
		}
		if left := lockFilesLeft(t, dir); len(left) != 0 {
			t.Fatalf("left %v", left)
		}
	})

	t.Run("live browser on the directory", func(t *testing.T) {
		dir := t.TempDir()
		p := fakechrome.Start(t, fakechrome.Options{UserDataDir: dir})
		singleton(t, dir, host, p.PID)
		_, err := ClearStaleSingleton(dir, true)
		wantCode(t, err, CodeInUse)
		if !strings.Contains(err.Error(), fmt.Sprint(p.PID)) || !strings.Contains(err.Error(), "profile kill") {
			t.Errorf("error = %v", err)
		}
		if left := lockFilesLeft(t, dir); len(left) != 4 {
			t.Fatalf("a live browser's locks were touched: left %v", left)
		}
		if p.Exited() {
			t.Fatal("the browser was ended")
		}
	})

	t.Run("other host", func(t *testing.T) {
		dir := t.TempDir()
		singleton(t, dir, "otherhost", 123)
		_, err := ClearStaleSingleton(dir, false)
		wantCode(t, err, CodeInUse)
		if len(lockFilesLeft(t, dir)) != 4 {
			t.Fatal("locks removed without holding the profile lock")
		}
		if _, err := ClearStaleSingleton(dir, true); err != nil {
			t.Fatal(err)
		}
		if left := lockFilesLeft(t, dir); len(left) != 0 {
			t.Fatalf("left %v", left)
		}
	})

	t.Run("missing directory", func(t *testing.T) {
		if _, err := ClearStaleSingleton(filepath.Join(t.TempDir(), "none"), true); err != nil {
			t.Fatal(err)
		}
	})
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return m
}

func get(m map[string]any, key string) any {
	var cur any = m
	for _, k := range strings.Split(key, ".") {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[k]
	}
	return cur
}

func TestSanitizePrefs(t *testing.T) {
	ud := t.TempDir()
	path := prefsPath(ud)
	writeFile(t, path, `{"profile":{"exit_type":"Crashed","exited_cleanly":false,"name":"Person 1"},
		"session":"not an object","extensions":{"settings":{"abc":{"x":1}}},"big":12345678901234567890}`)
	if err := SanitizePrefs(ud); err != nil {
		t.Fatal(err)
	}
	m := readJSON(t, path)
	want := map[string]string{
		"profile.exit_type": "Normal", "profile.exited_cleanly": "true", "session.restore_on_startup": "5",
		"session.startup_urls": "[]", "credentials_enable_service": "false", "profile.password_manager_enabled": "false",
		"profile.name": "Person 1", "extensions.settings.abc.x": "1", "big": "12345678901234567890",
	}
	for k, v := range want {
		if got := fmt.Sprint(get(m, k)); got != v {
			t.Errorf("%s = %s, want %s", k, got, v)
		}
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode: %v %v", fi, err)
	}

	// A corrupt file is set aside and replaced.
	writeFile(t, path, `{"profile": {`)
	if err := SanitizePrefs(ud); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(get(readJSON(t, path), "profile.exit_type")); got != "Normal" {
		t.Errorf("exit_type after corrupt = %s", got)
	}
	backups, _ := filepath.Glob(path + ".corrupt-*")
	if len(backups) != 1 {
		t.Fatalf("backups = %v", backups)
	}
	if b, _ := os.ReadFile(backups[0]); string(b) != `{"profile": {` {
		t.Errorf("backup = %q", b)
	}

	// A fresh profile gets a new file.
	fresh := t.TempDir()
	if err := SanitizePrefs(fresh); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(get(readJSON(t, prefsPath(fresh)), "session.restore_on_startup")); got != "5" {
		t.Errorf("fresh = %s", got)
	}
}

func TestPrefsSymlinksAreRefused(t *testing.T) {
	outside := t.TempDir()
	target := filepath.Join(outside, "Preferences")
	writeFile(t, target, `{"keep":true}`)

	ud := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ud, "Default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, prefsPath(ud)); err != nil {
		t.Fatal(err)
	}
	if err := SanitizePrefs(ud); err == nil {
		t.Error("a symlinked Preferences file was used")
	}
	ud2 := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(ud2, "Default")); err != nil {
		t.Fatal(err)
	}
	err := SanitizePrefs(ud2)
	wantCode(t, err, CodePathRefused)
	if b, _ := os.ReadFile(target); string(b) != `{"keep":true}` {
		t.Fatalf("the outside file changed: %s", b)
	}
}

func TestWriteDownloadPrefs(t *testing.T) {
	ud := t.TempDir()
	dl := filepath.Join(t.TempDir(), "dl")
	if err := WriteDownloadPrefs(ud, dl); err != nil {
		t.Fatal(err)
	}
	m := readJSON(t, prefsPath(ud))
	want := map[string]string{
		"download.default_directory": dl, "download.prompt_for_download": "false",
		"download.directory_upgrade": "true", "download.extensions_to_open": "", "savefile.default_directory": dl,
	}
	for k, v := range want {
		if got := fmt.Sprint(get(m, k)); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if get(m, "plugins.always_open_pdf_externally") != nil {
		t.Error("the PDF preference was set")
	}
	err := WriteDownloadPrefs(ud, "relative")
	wantCode(t, err, CodeOptionInvalid)
}
