//go:build windows

package proc

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWindowsListAndInfoFindSelf(t *testing.T) {
	procs, err := List()
	if err != nil {
		t.Fatal(err)
	}
	var me *Process
	for i := range procs {
		if procs[i].PID == os.Getpid() {
			me = &procs[i]
		}
	}
	if me == nil {
		t.Fatal("this process is not listed")
	}
	if me.Start == 0 || len(me.Args) == 0 || me.Exe == "" || me.PPID != os.Getppid() || me.Zombie {
		t.Fatalf("self = %+v", *me)
	}
	info, err := Info(os.Getpid())
	if err != nil || !sameInstance(*me, info) || info.PPID != me.PPID {
		t.Fatalf("Info = %+v, %v", info, err)
	}
	if _, err := Info(0x7ffffff0); !IsNotFound(err) {
		t.Errorf("Info(unused pid) = %v, want not found", err)
	}
}

func TestWindowsDirMatcherIgnoresCaseAndSeparators(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Work")
	m := NewDirMatcher(dir)
	for _, arg := range []string{"--user-data-dir=" + dir, "--User-Data-Dir=" + dir + `\`, "/user-data-dir=" + dir, "--user-data-dir=" + filepath.Join(filepath.Dir(dir), "WORK")} {
		if !m.MatchArg(arg) {
			t.Errorf("%q does not match", arg)
		}
	}
	if m.MatchArg("--user-data-dir=" + dir + "2") {
		t.Error("a sibling matches")
	}
	if !underRoots(filepath.Join(dir, "a"), []string{dir}) || underRoots(dir+"2", []string{dir}) {
		t.Error("underRoots")
	}
}

func TestWindowsLockfile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, WindowsLockFileName)
	f, err := os.Create(path) // open without delete sharing, as Chrome keeps it
	if err != nil {
		t.Fatal(err)
	}
	if res, err := ClearStaleLocks(dir, LockOptions{}); err != nil || res.Status != LockHeld {
		t.Fatalf("open lockfile: %+v, %v; want held", res, err)
	}
	f.Close()
	if res, err := ClearStaleLocks(dir, LockOptions{}); err != nil || res.Status != LockCleared {
		t.Fatalf("closed lockfile: %+v, %v; want cleared", res, err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("lockfile still there: %v", err)
	}
	if res, err := ClearStaleLocks(dir, LockOptions{}); err != nil || res.Status != LockAbsent {
		t.Fatalf("no lockfile: %+v, %v; want absent", res, err)
	}
}
