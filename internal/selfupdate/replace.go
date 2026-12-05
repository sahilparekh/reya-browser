package selfupdate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// tempPrefix starts the names of the files a replacement writes beside the binary; a run that
// was interrupted may leave one, which the next run removes.
const tempPrefix = ".reya-browser-update-"

// ErrBusy is returned when another update of the same binary is under way.
var ErrBusy = errors.New("another `reya-browser update` is running for this binary; try again when it has finished")

// diskFull explains an out-of-space error.
func diskFull(err error) error {
	if errors.Is(err, syscall.ENOSPC) {
		return fmt.Errorf("the disk is full: %w", err)
	}
	return err
}

// ResolveTarget follows symlinks to the file an update must replace, so a link (a package
// manager's or the user's own) is kept and the file it points to is replaced.
func ResolveTarget(exe string) (string, error) {
	p, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return "", err
	}
	p, err = filepath.Abs(p)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", p)
	}
	return p, nil
}

// CheckWritable makes sure a file can be created in the binary's directory, which replacing it
// needs. The error says what to do instead; nothing ever asks for more privileges.
func CheckWritable(target string) error {
	dir := filepath.Dir(target)
	f, err := os.CreateTemp(dir, tempPrefix+"probe-*")
	if err != nil {
		if errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS) {
			return fmt.Errorf("%s is not writable by this user, so %s cannot be replaced. "+
				"Run `reya-browser update` as the user who owns it, or reinstall with install.sh "+
				"into a directory you own (--dir ~/.local/bin)", dir, filepath.Base(target))
		}
		return diskFull(err)
	}
	name := f.Name()
	f.Close()
	return os.Remove(name)
}

// removeStale deletes temporary files an interrupted update left beside the binary. The
// caller holds the update lock, so none belongs to a running update.
func removeStale(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tempPrefix) && e.Type().IsRegular() {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// Replaced is what Replace did.
type Replaced struct {
	// Old is where the previous binary was kept (<binary>.old).
	Old string
	// Output is what the new binary printed for `version`.
	Output string
}

// Options tunes Replace; tests change them.
type Options struct {
	// MaxBinary caps the extracted binary; 0 means DefaultMaxArchive.
	MaxBinary int64
	// Check runs the binary at path to see that it starts; nil runs `path version`.
	Check func(ctx context.Context, path string) (string, error)
	// Want, when set, is the version the new binary must report; any other puts the previous
	// binary back.
	Want *Version
}

// RolledBackError says the new binary did not start and the previous one was put back.
type RolledBackError struct {
	Cause error
	// RestoreErr is set when putting the previous binary back failed too.
	RestoreErr error
	Old        string
}

func (e *RolledBackError) Error() string {
	if e.RestoreErr != nil {
		return fmt.Sprintf("the new binary failed its check (%v), and restoring the previous one failed (%v): copy %s back by hand", e.Cause, e.RestoreErr, e.Old)
	}
	return fmt.Sprintf("the new binary failed its check (%v); the previous binary was put back", e.Cause)
}

// Replace installs the binary from a verified release archive at target, the resolved path of
// the running binary. The caller holds Lock(target).
//
// The new binary is written to a temporary file in the same directory, synced and given the old
// file's mode; the old binary is kept as <target>.old; then a rename puts the new one in place,
// so the path always holds one whole binary, old or new, whatever interrupts the update. If the
// new binary does not answer `version`, the old one is put back the same way.
func Replace(ctx context.Context, archive, target string, o Options) (Replaced, error) {
	dir := filepath.Dir(target)
	limit := o.MaxBinary
	if limit <= 0 {
		limit = DefaultMaxArchive
	}
	check := o.Check
	if check == nil {
		check = CheckStarts
	}
	fi, err := os.Stat(target)
	if err != nil {
		return Replaced{}, err
	}
	removeStale(dir)

	tmp, err := os.CreateTemp(dir, tempPrefix+"new-*")
	if err != nil {
		return Replaced{}, diskFull(err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // gone after the rename; removes a half-written file otherwise
	err = extractBinary(archive, tmp, limit)
	if err == nil {
		err = tmp.Sync()
	}
	if err == nil {
		err = tmp.Chmod(fi.Mode().Perm())
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Replaced{}, diskFull(err)
	}

	old := target + ".old"
	if err := keepCopy(target, old); err != nil {
		return Replaced{}, fmt.Errorf("keeping the previous binary as %s: %w", old, diskFull(err))
	}
	if err := os.Rename(tmpName, target); err != nil {
		return Replaced{}, err
	}
	syncDir(dir)

	out, err := check(ctx, target)
	if err == nil && o.Want != nil {
		if got, ok := ReportedVersion(out); !ok || got.String() != o.Want.String() {
			err = fmt.Errorf("it reports %q, not version %s", out, o.Want)
		}
	}
	if err != nil {
		rb := &RolledBackError{Cause: err, Old: old}
		rb.RestoreErr = restore(old, target)
		return Replaced{Old: old}, rb
	}
	return Replaced{Old: old, Output: out}, nil
}

// keepCopy makes old a copy of target: a hard link when the file system allows, else a full copy
// written to a temporary name first. An existing old is replaced.
func keepCopy(target, old string) error {
	dir := filepath.Dir(target)
	tmp := filepath.Join(dir, tempPrefix+"old-"+fmt.Sprint(time.Now().UnixNano()))
	if err := os.Link(target, tmp); err != nil {
		if err := copyFile(target, tmp); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	if err := os.Rename(tmp, old); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// restore puts old back at target with a rename, keeping old.
func restore(old, target string) error {
	dir := filepath.Dir(target)
	tmp := filepath.Join(dir, tempPrefix+"restore-"+fmt.Sprint(time.Now().UnixNano()))
	if err := os.Link(old, tmp); err != nil {
		if err := copyFile(old, tmp); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	syncDir(dir)
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fi.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

// ReportedVersion reads the version from what `reya-browser version` printed
// ("reya-browser 0.2.0 (commit …, built …)").
func ReportedVersion(out string) (Version, bool) {
	f := strings.Fields(out)
	if len(f) < 2 || f[0] != "reya-browser" {
		return Version{}, false
	}
	return ParseVersion(f[1])
}

// CheckStarts runs `path version` and expects it to exit 0 within 15 seconds and to name the
// program.
func CheckStarts(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, path, "version")
	cmd.Stdout, cmd.Stderr = &out, &out
	// A child of the new binary that keeps the output open must not keep the check waiting:
	// the whole process group is killed at the deadline, and the output is given up on soon
	// after.
	ownGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) && cmd.Cancel != nil {
		// It exited but left children holding the output: they are still in its group.
		_ = cmd.Cancel()
	}
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	s := strings.TrimSpace(out.String())
	if len(s) > 300 {
		s = s[:300]
	}
	if err != nil {
		if s != "" {
			return s, fmt.Errorf("`%s version`: %v: %s", filepath.Base(path), err, s)
		}
		return s, fmt.Errorf("`%s version`: %v", filepath.Base(path), err)
	}
	if !strings.HasPrefix(s, "reya-browser ") {
		return s, fmt.Errorf("`%s version` printed %q, not a reya-browser version", filepath.Base(path), s)
	}
	return s, nil
}
