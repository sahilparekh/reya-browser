package webhook

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// KeyFile is the name of the signing key file in the data directory.
const KeyFile = "webhook-key"

// SecretPrefix starts every endpoint secret.
const SecretPrefix = "whsec_"

// keyBytes is the size of the master key.
const keyBytes = 32

// Keys holds the master key every endpoint's signing secret is derived from. The key lives in a
// private file (mode 0600) next to the API tokens; each endpoint's secret is
// HMAC-SHA256(key, "reya-browser webhook v1\x00" + endpoint id), so endpoints never share a
// secret and none can be learned from another. Rotating the key changes every endpoint's
// secret; a running service picks the new key up on its next delivery.
type Keys struct {
	path string

	mu      sync.Mutex
	key     []byte
	modTime time.Time
	size    int64
}

// NewKeys returns the key store for path. Nothing is read until it is used.
func NewKeys(path string) *Keys { return &Keys{path: path} }

// Path returns the key file's path.
func (k *Keys) Path() string { return k.path }

// Ensure creates the key file when there is none. Two processes racing to create it end up with
// the same key: the file is linked into place, which fails if it already exists.
func (k *Keys) Ensure() error {
	if _, err := os.Lstat(k.path); err == nil {
		_, err = k.load()
		return err
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("webhook key: %w", err)
	}
	key := make([]byte, keyBytes)
	if _, err := rand.Read(key); err != nil {
		return fmt.Errorf("webhook key: %w", err)
	}
	tmp, err := writeTemp(filepath.Dir(k.path), key)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if err := os.Link(tmp, k.path); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("webhook key: %w", err)
	}
	_, err = k.load()
	return err
}

// Rotate replaces the key with a new random one. Every endpoint's secret changes.
func (k *Keys) Rotate() error {
	key := make([]byte, keyBytes)
	if _, err := rand.Read(key); err != nil {
		return fmt.Errorf("webhook key: %w", err)
	}
	tmp, err := writeTemp(filepath.Dir(k.path), key)
	if err != nil {
		return err
	}
	if err := osperm.Replace(tmp, k.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("webhook key: %w", err)
	}
	k.mu.Lock()
	k.key, k.modTime, k.size = nil, time.Time{}, 0
	k.mu.Unlock()
	_, err = k.load()
	return err
}

// Secret returns the signing secret of an endpoint: SecretPrefix followed by 43 base64url
// characters. Receivers use the whole string as their HMAC key.
func (k *Keys) Secret(endpointID string) ([]byte, error) {
	key, err := k.load()
	if err != nil {
		return nil, err
	}
	m := hmac.New(sha256.New, key)
	m.Write([]byte("reya-browser webhook v1\x00"))
	m.Write([]byte(endpointID))
	return []byte(SecretPrefix + base64.RawURLEncoding.EncodeToString(m.Sum(nil))), nil
}

// load returns the key, reading the file again when it changed on disk. The file's type and
// mode are checked on every use, the cached key included, and again on the open file itself.
func (k *Keys) load() ([]byte, error) {
	fi, err := os.Lstat(k.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errors.New("webhook key: no key file yet; start the service or run `reya-browser webhook list` once")
		}
		return nil, fmt.Errorf("webhook key: %w", err)
	}
	if err := checkPrivate(k.path, nil, fi); err != nil {
		return nil, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.key != nil && fi.ModTime().Equal(k.modTime) && fi.Size() == k.size {
		return k.key, nil
	}
	f, err := openNoFollow(k.path)
	if err != nil {
		return nil, fmt.Errorf("webhook key: the key file cannot be opened as a plain file: %w", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("webhook key: %w", err)
	}
	if goruntime.GOOS == "windows" && !os.SameFile(fi, st) { // no O_NOFOLLOW there
		return nil, errors.New("webhook key: the key file changed while it was read; try again")
	}
	if err := checkPrivate(k.path, f, st); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, 1<<10))
	if err != nil {
		return nil, fmt.Errorf("webhook key: %w", err)
	}
	key, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(key) < keyBytes {
		return nil, errors.New("webhook key: the key file is damaged; rotate it with `reya-browser webhook rotate`")
	}
	k.key, k.modTime, k.size = key, st.ModTime(), st.Size()
	return key, nil
}

// checkPrivate refuses a key file that is a link, not a plain file, or that other users may
// read or write (on Windows: whose access list lets them in, or that belongs to another user).
// f, when not nil, is the open file fi describes.
func checkPrivate(path string, f *os.File, fi fs.FileInfo) error {
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return errors.New("webhook key: the key file is not a plain file")
	}
	if goruntime.GOOS == "windows" {
		open, foreign := osperm.TooOpen(path, fi, 0o077), osperm.OwnedByOther(path, fi)
		if f != nil {
			open, foreign = osperm.TooOpenFile(f, fi, 0o077), osperm.OwnedByOtherFile(f, fi)
		}
		switch {
		case foreign:
			return errors.New("webhook key: the key file belongs to another user")
		case open:
			return errors.New("webhook key: the key file may be read by other users (its access list lets them in); rotate it with `reya-browser webhook rotate`")
		}
		return nil
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("webhook key: the key file may be read by other users (mode %04o); chmod 600 it", fi.Mode().Perm())
	}
	return nil
}

// writeTemp writes the encoded key to a new 0600 file in dir and returns its path.
func writeTemp(dir string, key []byte) (string, error) {
	f, err := osperm.CreateTempPrivate(dir, ".webhook-key-*")
	if err != nil {
		return "", fmt.Errorf("webhook key: %w", err)
	}
	name := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
			_ = os.Remove(name)
		}
	}()
	if _, err := io.WriteString(f, base64.RawURLEncoding.EncodeToString(key)+"\n"); err != nil {
		return "", fmt.Errorf("webhook key: %w", err)
	}
	if err := f.Sync(); err != nil {
		return "", fmt.Errorf("webhook key: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("webhook key: %w", err)
	}
	ok = true
	return name, nil
}
