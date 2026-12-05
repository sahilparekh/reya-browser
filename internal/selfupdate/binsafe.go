package selfupdate

import (
	"fmt"
	"os"
	"path/filepath"
)

// CheckBinaryLocation refuses a binary that another account could replace: one whose file or
// directory (both the path given and, when it is a link, the file it points to) is writable by
// users other than its owner, or belongs to an account that is neither this user nor the
// system's (root on Unix; SYSTEM, Administrators or TrustedInstaller on Windows). A background
// job started at every login, or an update, would otherwise run whatever such a user put there.
func CheckBinaryLocation(exe string) error {
	if !filepath.IsAbs(exe) {
		return fmt.Errorf("cannot tell where this binary is (%q)", exe)
	}
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return fmt.Errorf("cannot resolve %s: %w", exe, err)
	}
	// The directory the job names, the binary there (a link's own permission bits mean
	// nothing: only its owner and directory decide who can change it), then, for a link, the
	// directory and file it points to.
	if err := checkEntry(exe, filepath.Dir(exe), false); err != nil {
		return err
	}
	if real == exe {
		return checkEntry(exe, exe, false)
	}
	for _, c := range []struct {
		p         string
		ownerOnly bool
	}{{exe, true}, {filepath.Dir(real), false}, {real, false}} {
		if err := checkEntry(exe, c.p, c.ownerOnly); err != nil {
			return err
		}
	}
	return nil
}

func checkEntry(exe, p string, ownerOnly bool) error {
	fi, err := os.Lstat(p)
	if err != nil {
		return fmt.Errorf("cannot check %s: %w", p, err)
	}
	why := ""
	if ownerOnly {
		why = foreignOwner(p, fi)
	} else {
		why = unsafeEntry(p, fi)
	}
	if why != "" {
		return unsafeLocation(exe, p, why)
	}
	return nil
}

func unsafeLocation(exe, p, why string) error {
	return fmt.Errorf("refusing to use %s: %s %s, so another account could replace the binary. "+
		"Install reya-browser into a directory only you (or the system) can change, such as %s, and run it from there",
		exe, p, why, safeExample)
}
