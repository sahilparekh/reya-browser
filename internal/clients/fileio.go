package clients

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// resolveLink follows a symbolic link to the file it names, so the file is written and the link
// stays. A link to a file that does not exist yet resolves to that file's path.
func resolveLink(p string) (string, error) {
	for range 40 {
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return p, nil
		}
		if err != nil {
			return "", err
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			return p, nil
		}
		target, err := os.Readlink(p)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(p), target)
		}
		p = target
	}
	return "", fmt.Errorf("%s: too many symbolic links", p)
}

// writeFile replaces the settings file of st with data: it checks the file did not change since
// it was read, copies it to a timestamped backup beside it, and writes a temporary file that is
// renamed over it, with the same permissions. A new file's directory is created.
func writeFile(e Env, st Status, data []byte) (backup string, err error) {
	target := st.real
	if target == "" {
		target = st.File
	}
	mode := st.mode
	if st.FileExists {
		fi, err := os.Stat(target)
		if err != nil {
			return "", err
		}
		if fi.Mode().Perm()&0o200 == 0 {
			return "", fmt.Errorf("%s is read-only; nothing changed", target)
		}
		now, err := os.ReadFile(target)
		if err != nil {
			return "", err
		}
		if !bytes.Equal(now, st.src) {
			return "", fmt.Errorf("%s changed while this ran; nothing changed, run it again", target)
		}
		if backup, err = writeBackup(e, target, st.src, mode); err != nil {
			return "", fmt.Errorf("backup: %w", err)
		}
	} else {
		if _, err := os.Stat(target); err == nil {
			return "", fmt.Errorf("%s appeared while this ran; nothing changed, run it again", target)
		}
		mode = 0o600
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return "", err
		}
	}
	return backup, atomicWrite(target, data, mode)
}

func writeBackup(e Env, target string, data []byte, mode os.FileMode) (string, error) {
	now := time.Now
	if e.Now != nil {
		now = e.Now
	}
	stamp := now().Format("20060102-150405")
	for i := 1; ; i++ {
		name := target + ".bak-" + stamp
		if i > 1 {
			name = fmt.Sprintf("%s-%d", name, i)
		}
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode|0o200)
		if errors.Is(err, fs.ErrExist) && i < 100 {
			continue
		}
		if err != nil {
			return "", err
		}
		_, err = f.Write(data)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(name)
			return "", err
		}
		return name, nil
	}
}

func atomicWrite(target string, data []byte, mode os.FileMode) error {
	dir, base := filepath.Split(target)
	if dir == "" {
		dir = "."
	}
	f, err := os.CreateTemp(dir, "."+base+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Chmod(mode); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		return err
	}
	ok = true
	return nil
}
