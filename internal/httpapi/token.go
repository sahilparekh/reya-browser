package httpapi

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// maxTokenFile bounds what ReadTokenFile reads.
const maxTokenFile = 4 << 10

// NewToken returns a random bearer token: 32 random bytes, base64url without padding.
func NewToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("httpapi: token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// WriteTokenFile writes token to path with mode 0600, atomically: it is written to a new file in
// the same directory, synced, then renamed over path, so a reader sees the old token or the new
// one, never a part. The directory must already exist.
func WriteTokenFile(path, token string) error {
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return errors.New("httpapi: a token must be one word")
	}
	if err := checkPrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".token-*")
	if err != nil {
		return fmt.Errorf("httpapi: token file: %w", err)
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return fmt.Errorf("httpapi: token file: %w", err)
	}
	if _, err := io.WriteString(f, token+"\n"); err != nil {
		_ = f.Close()
		return fmt.Errorf("httpapi: token file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("httpapi: token file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("httpapi: token file: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("httpapi: token file: %w", err)
	}
	ok = true
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// ReadTokenFile reads a token WriteTokenFile wrote. It refuses a symbolic link, a file other
// users may read or write, and a file of another user: a token others can read is not a secret.
func ReadTokenFile(path string) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("httpapi: token file: %w", err)
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return "", fmt.Errorf("httpapi: token file %s is a symbolic link", path)
	case !fi.Mode().IsRegular():
		return "", fmt.Errorf("httpapi: token file %s is not a regular file", path)
	case fi.Mode().Perm()&0o077 != 0:
		return "", fmt.Errorf("httpapi: token file %s is open to other users (mode %#o); make it 0600", path, fi.Mode().Perm())
	}
	if err := checkOwner(fi, path); err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("httpapi: token file: %w", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxTokenFile))
	if err != nil {
		return "", fmt.Errorf("httpapi: token file: %w", err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" || strings.ContainsAny(tok, " \t\r\n") {
		return "", fmt.Errorf("httpapi: token file %s does not hold a token", path)
	}
	return tok, nil
}
