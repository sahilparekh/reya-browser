// Package permtest lets tests set up and inspect "who can reach this file" the same way on
// every system. Chmod and Perm are drop-ins for os.Chmod and FileInfo.Mode().Perm(): on Unix
// they are exactly those; on Windows, where mode bits mean nothing, Chmod grants Everyone read
// (and write, for a mode with group or other write bits) access through the file's access list,
// or makes the file private, and Perm reports 0o600/0o700 for a private file or folder and
// 0o644/0o755 (0o666/0o777 when others may write) otherwise.
//
// It is for tests only.
package permtest

import (
	"io/fs"
	"os"
	"runtime"
	"testing"
)

// Symlink creates a symbolic link, or skips the test on Windows when the account may not create
// one (that needs Developer Mode or an elevated token).
func Symlink(t testing.TB, oldname, newname string) {
	t.Helper()
	if err := os.Symlink(oldname, newname); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("creating a symbolic link needs a privilege this account lacks:", err)
		}
		t.Fatal(err)
	}
}

// Perm returns the permission bits of path (following a final link, like os.Stat).
func Perm(t testing.TB, path string) fs.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return report(t, path, fi)
}

// LPerm is Perm without following a final link (like os.Lstat).
func LPerm(t testing.TB, path string) fs.FileMode {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return report(t, path, fi)
}

// report returns perm and, on Windows, logs the access list of a file that is not private, so
// a failing assertion says who else can reach it.
func report(t testing.TB, path string, fi fs.FileInfo) fs.FileMode {
	t.Helper()
	m := perm(path, fi)
	if runtime.GOOS == "windows" && m&0o077 != 0 {
		t.Logf("%s is not private: %s", path, describe(path))
	}
	return m
}
