package cft

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// holdWait bounds how long Hold waits while Prune has a build locked.
var holdWait = 5 * time.Second

// Hold marks the build of the cache rooted at root that holds exe as in use
// until release is called: a shared lock on the build directory, which Prune
// must take exclusively to remove the build. Every launch from the cache
// holds its build until the browser has exited. An exe outside the cache
// needs no mark (release does nothing). An error means the build is being
// removed or is gone.
//
// On systems without flock the mark is not kept.
func Hold(root, exe string) (release func(), err error) {
	none := func() {}
	if root == "" || exe == "" {
		return none, nil
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(exe))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return none, nil
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) < 3 {
		return none, nil
	}
	if _, ok := parseVersion(parts[0]); !ok || !Platform(parts[1]).valid() {
		return none, nil
	}
	dir := filepath.Join(root, parts[0], parts[1])
	f, err := openBuildDir(dir)
	if err != nil {
		return nil, fmt.Errorf("the Chrome for Testing build %s is not in the cache any more: %w", parts[0], err)
	}
	deadline := time.Now().Add(holdWait)
	for {
		ok, err := trySharedLock(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("the Chrome for Testing build %s is being removed from the cache", parts[0])
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Prune renames a build away before it lets go of it: the build must still be where the
	// executable was found.
	if _, err := os.Stat(exe); err != nil {
		unlockFile(f)
		f.Close()
		return nil, fmt.Errorf("the Chrome for Testing build %s was removed from the cache: %w", parts[0], err)
	}
	return func() { unlockFile(f); f.Close() }, nil
}

// openBuildDir opens a build directory for locking; a link is refused.
func openBuildDir(dir string) (*os.File, error) {
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, errors.New("not a directory")
	}
	return os.Open(dir)
}

// tryRemoveLock takes the build directory exclusively, which fails while a
// running browser holds it (see Hold).
func tryRemoveLock(dir string) (func(), bool) {
	f, err := openBuildDir(dir)
	if err != nil {
		return nil, false
	}
	if ok, err := tryFileLock(f); !ok || err != nil {
		f.Close()
		return nil, false
	}
	if runtime.GOOS == "windows" {
		// A directory carries no lock there, and an open handle to it would make the rename
		// that removes the build fail; a build in use is protected by its open files instead.
		f.Close()
		return func() {}, true
	}
	return func() { unlockFile(f); f.Close() }, true
}
