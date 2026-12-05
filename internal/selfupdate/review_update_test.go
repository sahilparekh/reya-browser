package selfupdate

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// CheckStarts promises to give up after its timeout, but exec.CommandContext only kills the
// direct child: a grandchild that inherited the stdout pipe keeps cmd.Run waiting (no
// WaitDelay), so `update` hangs with the new, unverified binary in place and the lock held.
func TestReviewCheckStartsHangsOnForkedChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in binary is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "reya-browser")
	// Both sleeps exit on their own after 6s, so nothing is left running.
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 6 &\nsleep 6\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	_, err := CheckStarts(ctx, bin)
	if took := time.Since(start); took > 4*time.Second {
		t.Fatalf("CheckStarts returned after %v (err %v); its deadline was 1s: a child holding stdout blocks it", took, err)
	}
}

// When the check's result cannot be recorded (update-check.json unwritable, here a
// directory), the next check still waits a day: the checker keeps the time in memory.
func TestReviewDailyCheckRetriesHourlyWhenCacheUnwritable(t *testing.T) {
	f := newFake(t, "v0.3.0", nil)
	data := t.TempDir()
	if err := os.Mkdir(filepath.Join(data, CheckFile), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ch := &Checker{Client: f.client(), Channel: "stable", DataDir: data, Now: func() time.Time { return now }}
	ch.Rand = func(n int64) int64 { return n - 1 }
	ch.Once(context.Background())
	// What Run does next (the file could not be written, so only the checker remembers):
	if _, ok := ReadCheck(data); ok {
		t.Fatal("the cache was readable")
	}
	d := ch.nextDelay()
	if d < CheckInterval {
		t.Fatalf("after a check whose result could not be saved, the next check comes in %v, not a day", d)
	}
}

// Detect classifies package-managed installs as plain releases, so `update` overwrites a file a
// package manager owns (a single-user Nix store is writable; mise/asdf/aqua version dirs and an
// Intel Homebrew cask under /usr/local/Caskroom are user-writable).
func TestReviewDetectMissesManagedInstalls(t *testing.T) {
	for _, p := range []string{
		"/nix/store/0123456789abcdfghijklmnpqrsvwxyz-reya-browser-0.2.0/bin/reya-browser",
		"/home/u/.local/share/mise/installs/reya-browser/0.2.0/reya-browser",
		"/home/u/.asdf/installs/reya-browser/0.2.0/bin/reya-browser",
		"/home/u/.local/share/aquaproj-aqua/pkgs/github_release/github.com/sahilparekh/reya-browser/v0.2.0/reya-browser",
		"/usr/local/Caskroom/reya-browser/0.2.0/reya-browser",
	} {
		in := Detect(Probe{Path: p, Version: "0.2.0", Home: "/home/u"})
		if in.Method == MethodRelease {
			t.Errorf("%s: detected as %q, so update would overwrite a package-managed file", p, in.Method)
		}
	}
}

// Plain substring matching blocks plain installs whose path merely contains a package
// manager's name as a directory (a user called pipx, a checkout called homebrew).
func TestReviewDetectFalsePositiveOnDirectoryNames(t *testing.T) {
	for _, p := range []string{
		"/home/pipx/.local/bin/reya-browser",
		"/Users/me/src/homebrew/bin/reya-browser",
	} {
		in := Detect(Probe{Path: p, Version: "0.2.0", Home: "/home/x"})
		if in.Method != MethodRelease {
			t.Errorf("%s: a plain install detected as %q; update refuses to replace it", p, in.Method)
		}
	}
}

// SemVer 11.4.3: an identifier with a hyphen ("-1") is alphanumeric and sorts after numeric
// ones; comparePreID parses it with Atoi as the number -1.
func TestReviewPreReleaseHyphenIdentifierOrder(t *testing.T) {
	a, ok1 := ParseVersion("1.0.0-alpha.-1")
	b, ok2 := ParseVersion("1.0.0-alpha.1")
	if !ok1 || !ok2 {
		t.Skip("not parsed")
	}
	if a.Compare(b) <= 0 {
		t.Errorf("1.0.0-alpha.-1 sorts before 1.0.0-alpha.1; SemVer puts it after")
	}
}

// SemVer forbids leading zeros in numeric pre-release identifiers. ParseVersion accepts them,
// and Compare then calls two different versions equal ("up to date").
func TestReviewPreReleaseLeadingZeroAccepted(t *testing.T) {
	a, ok := ParseVersion("1.0.0-rc.01")
	if !ok {
		return
	}
	b, _ := ParseVersion("1.0.0-rc.1")
	t.Errorf("1.0.0-rc.01 was accepted (Compare with 1.0.0-rc.1 = %d although the tags differ)", a.Compare(b))
}
