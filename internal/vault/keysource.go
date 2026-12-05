package vault

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/zalando/go-keyring"

	"github.com/sahilparekh/reya-browser/internal/testbin"
)

// Environment variables read by DefaultKeySources.
const (
	// EnvKey holds a base64url-encoded 32-byte master key. It is read once and then
	// removed from the process environment so child processes never inherit it.
	EnvKey = "REYA_BROWSER_VAULT_KEY"
	// EnvKeyFile names a file holding the encoded key (Docker secrets, systemd credentials).
	EnvKeyFile = "REYA_BROWSER_VAULT_KEY_FILE"
)

// KeyringService is the OS keyring service name. Entries use the user name
// "vault:<vault_id>" (and "vault:<vault_id>:next" during key rotation), so two data
// directories on one host never share or overwrite an entry.
const KeyringService = "reya-browser"

// Slot names a key slot in a writable key source.
type Slot string

// Key slots.
const (
	SlotCurrent Slot = ""     // the vault's key
	SlotNext    Slot = "next" // the new key while a rotation is in progress
)

// ErrNoKey is returned by a KeySource that holds no key for the vault.
var ErrNoKey = errors.New("vault: no key in this source")

// KeyRequest tells a key source which vault the key is for.
type KeyRequest struct {
	VaultID string
	// DataDir is the application data directory. Key files inside it are refused:
	// a backup of the directory would carry the key along with the ciphertext.
	DataDir string
}

// KeySource is one place the master key may come from. Load returns a fresh copy of
// the 32-byte key, which the caller wipes, or ErrNoKey when the source has none. Any
// other error means the source could not be asked (for example no keyring service).
type KeySource interface {
	Name() string
	Load(req KeyRequest) ([]byte, error)
}

// WritableKeySource is a key source that can also store keys: the OS keyring. Only a
// writable source can create a vault key or take part in automatic key rotation.
type WritableKeySource interface {
	KeySource
	LoadSlot(vaultID string, slot Slot) ([]byte, error)
	Store(vaultID string, slot Slot, key []byte) error
	Delete(vaultID string, slot Slot) error
}

// KeyMaterial holds an encoded key that must be shown to a human exactly once (key
// init or rotation with an env or file key source). It never prints its content
// through fmt, slog or JSON; use WriteTo, then Wipe.
type KeyMaterial struct{ b []byte }

// WriteTo writes the encoded key to w.
func (k *KeyMaterial) WriteTo(w io.Writer) (int64, error) {
	n, err := w.Write(k.b)
	return int64(n), err
}

// Wipe zeroes the key.
func (k *KeyMaterial) Wipe() { wipe(k.b) }

// String implements fmt.Stringer without revealing the key.
func (k KeyMaterial) String() string { return "[vault key]" }

// GoString implements fmt.GoStringer without revealing the key.
func (k KeyMaterial) GoString() string { return "vault.KeyMaterial{[redacted]}" }

// Format implements fmt.Formatter so every verb prints the redacted form.
func (k KeyMaterial) Format(f fmt.State, _ rune) { io.WriteString(f, "[vault key]") }

// MarshalJSON refuses to encode the key.
func (k KeyMaterial) MarshalJSON() ([]byte, error) { return []byte(`"[vault key]"`), nil }

// EncodeKey returns the base64url (unpadded) form of a key, as used by EnvKey and key files.
func EncodeKey(key []byte) []byte {
	out := make([]byte, base64.RawURLEncoding.EncodedLen(len(key)))
	base64.RawURLEncoding.Encode(out, key)
	return out
}

// decodeKey accepts base64url or standard base64, padded or not, with surrounding
// whitespace. The error never includes the input.
func decodeKey(s []byte) ([]byte, error) {
	s = bytes.TrimSpace(s)
	for _, enc := range []*base64.Encoding{base64.RawURLEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.StdEncoding} {
		out := make([]byte, enc.DecodedLen(len(s)))
		n, err := enc.Decode(out, s)
		if err == nil && n == KeySize {
			return out[:n], nil
		}
		wipe(out)
	}
	return nil, errors.New("not a base64 encoded 32-byte key")
}

// staticSource holds a key in memory (taken from the environment, or for tests).
type staticSource struct {
	name string
	key  []byte
}

// NewStaticKeySource returns a source that always answers with a copy of key.
// It is used for the environment key and for scratch vaults.
func NewStaticKeySource(name string, key []byte) KeySource {
	return &staticSource{name: name, key: bytes.Clone(key)}
}

func (s *staticSource) Name() string { return s.name }

func (s *staticSource) Load(KeyRequest) ([]byte, error) {
	if len(s.key) != KeySize {
		return nil, fmt.Errorf("key from %s is not %d bytes", s.name, KeySize)
	}
	return bytes.Clone(s.key), nil
}

// TakeEnvKey reads EnvKey, removes it from the environment and returns a source
// holding it, or nil when the variable is unset or empty.
func TakeEnvKey() (KeySource, error) {
	v, ok := os.LookupEnv(EnvKey)
	os.Unsetenv(EnvKey)
	if !ok || v == "" {
		return nil, nil
	}
	raw := []byte(v)
	key, err := decodeKey(raw)
	wipe(raw)
	if err != nil {
		return nil, newErr(CodeKeyUnavailable, EnvKey+" is not a base64url-encoded 32-byte key")
	}
	src := &staticSource{name: "env", key: key}
	return src, nil
}

// FileKeySource reads the key from a file, which must live outside the data
// directory and pass keyFileAllowed: either a file of the current user with mode
// 0600 or 0400, or a root-owned file that no group or other user can write (such as
// a container secret, root-owned 0444) inside a directory owned by root or by the
// current user that no group or other user can write.
type FileKeySource struct{ Path string }

// NewFileKeySource returns a source reading path.
func NewFileKeySource(path string) *FileKeySource { return &FileKeySource{Path: path} }

// Name implements KeySource.
func (s *FileKeySource) Name() string { return "file" }

// keyFileAllowed is the ownership and permission rule for key files.
//
// A file of the current user must have no group or other permissions (0600 or
// 0400). A file owned by root is also accepted when no group or other user can write
// it and its directory, owned by root or the current user, cannot be written by group
// or other either: that is how container runtimes mount secrets (root-owned, 0444,
// in a root-owned directory), and only root could have put the key there. Such a file
// may be readable by other users of the same system; inside a container that is the
// runtime's isolation boundary. Anything else is refused.
func keyFileAllowed(fileUID uint32, fileMode os.FileMode, dirUID uint32, dirMode os.FileMode, me int) error {
	switch {
	case int(fileUID) == me:
		if fileMode.Perm()&0o177 != 0 {
			return newErr(CodeKeyUnavailable, "the key file must have mode 0600 or 0400")
		}
		return nil
	case fileUID == 0:
		if fileMode.Perm()&0o022 != 0 {
			return newErr(CodeKeyUnavailable, "the root-owned key file is writable by group or others")
		}
		if (dirUID != 0 && int(dirUID) != me) || dirMode.Perm()&0o022 != 0 {
			return newErr(CodeKeyUnavailable, "the root-owned key file is in a directory others can write")
		}
		return nil
	}
	return newErr(CodeKeyUnavailable, "the key file is owned by another user")
}

// Load implements KeySource.
func (s *FileKeySource) Load(req KeyRequest) ([]byte, error) {
	if req.DataDir != "" && isInside(s.Path, req.DataDir) {
		return nil, newErr(CodeKeyUnavailable, "the key file is inside the data directory; move it elsewhere")
	}
	// Symlinks in the configured path are resolved once, up front (orchestrators
	// mount secrets behind symlinks); the resolved file is then opened without
	// following a symlink, and the checks below apply to the open descriptor, so the
	// file cannot be swapped between check and read.
	path, err := filepath.EvalSymlinks(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoKey
	}
	if err != nil {
		return nil, wrapErr(err, CodeKeyUnavailable, "cannot read the key file")
	}
	if fi, err := os.Lstat(path); err == nil && !fi.Mode().IsRegular() {
		return nil, newErr(CodeKeyUnavailable, "the key file is not a regular file") // never block on a FIFO
	}
	f, err := os.OpenFile(path, os.O_RDONLY|oNoFollow, 0)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, ErrNoKey
	case err != nil && isSymlinkLoop(err):
		return nil, newErr(CodeKeyUnavailable, "the key file is a symbolic link; point the key source at the file itself")
	case err != nil:
		return nil, wrapErr(err, CodeKeyUnavailable, "cannot read the key file")
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, wrapErr(err, CodeKeyUnavailable, "cannot read the key file")
	}
	if !fi.Mode().IsRegular() {
		return nil, newErr(CodeKeyUnavailable, "the key file is not a regular file")
	}
	di, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return nil, wrapErr(err, CodeKeyUnavailable, "cannot check the key file's directory")
	}
	if handled, err := keyFileOS(f, fi, filepath.Dir(path), di); handled {
		if err != nil {
			return nil, err
		}
	} else if err := keyFileUnix(fi, di); err != nil {
		return nil, err
	}
	if fi.Size() > 1024 {
		return nil, newErr(CodeKeyUnavailable, "the key file is too large")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 1025))
	if err != nil {
		return nil, wrapErr(err, CodeKeyUnavailable, "cannot read the key file")
	}
	defer wipe(raw)
	key, err := decodeKey(raw)
	if err != nil {
		return nil, newErr(CodeKeyUnavailable, "the key file does not hold a base64url-encoded 32-byte key")
	}
	return key, nil
}

// keyFileUnix applies keyFileAllowed to the key file and its directory.
func keyFileUnix(fi, di os.FileInfo) error {
	fileUID, ok1 := fileOwner(fi)
	dirUID, ok2 := fileOwner(di)
	if !ok1 || !ok2 {
		return newErr(CodeKeyUnavailable, "cannot determine the owner of the key file on this system")
	}
	if err := keyFileAllowed(fileUID, fi.Mode(), dirUID, di.Mode(), currentUID()); err != nil {
		return err
	}
	return nil
}

// KeyringBackend is the minimal keyring API: the shape of github.com/zalando/go-keyring.
// Get returns keyring.ErrNotFound for a missing entry.
type KeyringBackend interface {
	Get(service, user string) (string, error)
	Set(service, user, password string) error
	Delete(service, user string) error
}

// errKeyringInTest is returned by the OS keyring backend inside test binaries.
var errKeyringInTest = errors.New("vault: the OS keyring is never used from tests")

// osKeyring calls the host keyring (macOS Keychain via /usr/bin/security, or the
// Secret Service over D-Bus on Linux).
type osKeyring struct{}

// OSKeyring returns the host keyring backend. Inside a test binary every call fails,
// so no test can read or write the developer's Keychain or Secret Service, whatever
// key sources it builds.
func OSKeyring() KeyringBackend { return osKeyring{} }

func (osKeyring) Get(service, user string) (string, error) {
	if testbin.Running() {
		return "", errKeyringInTest
	}
	return keyring.Get(service, user)
}

func (osKeyring) Set(service, user, password string) error {
	if testbin.Running() {
		return errKeyringInTest
	}
	return keyring.Set(service, user, password)
}

func (osKeyring) Delete(service, user string) error {
	if testbin.Running() {
		return errKeyringInTest
	}
	return keyring.Delete(service, user)
}

// KeyringSource stores vault keys in a keyring backend.
type KeyringSource struct{ backend KeyringBackend }

// NewKeyringSource returns a writable key source over backend.
func NewKeyringSource(backend KeyringBackend) *KeyringSource { return &KeyringSource{backend: backend} }

// Name implements KeySource.
func (s *KeyringSource) Name() string { return "keyring" }

func keyringUser(vaultID string, slot Slot) string {
	if slot == SlotCurrent {
		return "vault:" + vaultID
	}
	return "vault:" + vaultID + ":" + string(slot)
}

// Load implements KeySource.
func (s *KeyringSource) Load(req KeyRequest) ([]byte, error) {
	return s.LoadSlot(req.VaultID, SlotCurrent)
}

// LoadSlot implements WritableKeySource.
func (s *KeyringSource) LoadSlot(vaultID string, slot Slot) ([]byte, error) {
	v, err := s.backend.Get(KeyringService, keyringUser(vaultID, slot))
	if errors.Is(err, keyring.ErrNotFound) {
		return nil, ErrNoKey
	}
	if err != nil {
		return nil, wrapErr(err, CodeKeyUnavailable, "the OS keyring is not available")
	}
	key, err := decodeKey([]byte(v))
	if err != nil {
		return nil, newErr(CodeKeyUnavailable, "the keyring entry does not hold a valid key")
	}
	return key, nil
}

// Store implements WritableKeySource. It reads the entry back and compares it, so a
// keyring that silently drops writes is detected before the key is relied on.
func (s *KeyringSource) Store(vaultID string, slot Slot, key []byte) error {
	enc := EncodeKey(key)
	defer wipe(enc)
	if err := s.backend.Set(KeyringService, keyringUser(vaultID, slot), string(enc)); err != nil {
		return wrapErr(err, CodeKeyUnavailable, "cannot store the key in the OS keyring")
	}
	back, err := s.LoadSlot(vaultID, slot)
	if err != nil {
		return wrapErr(err, CodeKeyUnavailable, "the OS keyring did not keep the key")
	}
	defer wipe(back)
	if !keysEqual(back, key) {
		return newErr(CodeKeyUnavailable, "the OS keyring returned a different key than was stored")
	}
	return nil
}

// Delete implements WritableKeySource. A missing entry is not an error.
func (s *KeyringSource) Delete(vaultID string, slot Slot) error {
	err := s.backend.Delete(KeyringService, keyringUser(vaultID, slot))
	if err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return wrapErr(err, CodeKeyUnavailable, "cannot delete the keyring entry")
	}
	return nil
}

// KeyConfig selects the default key sources.
type KeyConfig struct {
	// Keyring enables the OS keyring (the service and the CLI always pass true).
	Keyring bool
	// Configured is true only for the configured data directory. Scratch and test
	// vaults pass false and never touch the host keyring.
	Configured bool
	// Backend overrides the keyring backend; nil means OSKeyring().
	Backend KeyringBackend
}

// DefaultKeySources builds the sources in priority order: the environment key (taken
// out of the environment), the key file named by EnvKeyFile, then the OS keyring when
// enabled for the configured data directory.
func DefaultKeySources(cfg KeyConfig) ([]KeySource, error) {
	var out []KeySource
	env, err := TakeEnvKey()
	if err != nil {
		return nil, err
	}
	if env != nil {
		out = append(out, env)
	}
	if p := os.Getenv(EnvKeyFile); p != "" {
		out = append(out, NewFileKeySource(p))
	}
	if cfg.Keyring && cfg.Configured {
		b := cfg.Backend
		if b == nil {
			b = OSKeyring()
		}
		out = append(out, NewKeyringSource(b))
	}
	return out, nil
}
