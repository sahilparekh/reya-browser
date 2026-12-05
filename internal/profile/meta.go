package profile

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// File and directory names inside a profile directory.
const (
	// MetaFile holds the profile's metadata.
	MetaFile = "profile.json"
	// LockFile is flocked while a session uses the profile.
	LockFile = ".lock"
	// UserDataDir is the browser's --user-data-dir.
	UserDataDir = "user-data"
	// cloningMarker marks a profile directory whose clone has not finished.
	cloningMarker = ".cloning"
)

// SchemaVersion is the version of profile.json this package writes.
const SchemaVersion = 1

// maxMetaBytes bounds profile.json.
const maxMetaBytes = 1 << 20

// Keychain modes. "mock" launches with the mock keychain (macOS) or the basic password store
// (Linux), so the daemon can read its own cookies offline; "real" uses the OS keychain.
const (
	KeychainMock = "mock"
	KeychainReal = "real"
)

// Login states recorded per domain.
const (
	StateLive       = "live"
	StateExpired    = "expired"
	StateAbsent     = "absent"
	StateUnreadable = "unreadable"
)

// DomainState is the last known login state of one site.
type DomainState struct {
	Domain    string     `json:"domain"`
	State     string     `json:"state"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	CheckedAt time.Time  `json:"checked_at,omitzero"`
}

// Meta is the content of profile.json.
type Meta struct {
	Schema        int                 `json:"schema"`
	Name          string              `json:"name"`
	CreatedAt     time.Time           `json:"created_at"`
	LastUsedAt    time.Time           `json:"last_used_at,omitzero"`
	Engine        string              `json:"engine"`
	EngineVersion string              `json:"engine_version,omitempty"`
	FingerprintID string              `json:"fingerprint_id,omitempty"`
	Keychain      string              `json:"keychain"`
	AuthCookies   map[string][]string `json:"auth_cookies,omitempty"`
	Domains       []DomainState       `json:"domains"`
	LastSession   string              `json:"last_session,omitempty"`
	Notes         string              `json:"notes"`
	// Proxy is the profile's own proxy, used by its sessions unless a session names another.
	Proxy *ProxySetting `json:"proxy,omitempty"`
}

// ProxySetting is a stored proxy: its URL, whose credentials are only ever <secret>NAME</secret>
// placeholders, and the name of the secret holding the credentials. It holds no secret value.
// Off records that the profile runs without a proxy, even when one is configured by default
// (no setting at all means the default applies).
type ProxySetting struct {
	URL    string `json:"url,omitempty"`
	Secret string `json:"secret,omitempty"`
	Off    bool   `json:"off,omitempty"`
}

// RealKeychain reports whether the profile uses the OS keychain.
func (m Meta) RealKeychain() bool { return m.Keychain == KeychainReal }

// readMeta reads dir/profile.json. A missing file yields defaults derived from the directory
// (a profile directory moved in by hand), so the profile stays usable.
func readMeta(dir, name string) (Meta, error) {
	path := filepath.Join(dir, MetaFile)
	f, err := os.OpenFile(path, os.O_RDONLY|oNoFollow, 0)
	if errors.Is(err, fs.ErrNotExist) {
		m := Meta{Schema: SchemaVersion, Name: name, Engine: "chrome", Keychain: KeychainMock, Domains: []DomainState{}}
		if fi, err := os.Lstat(dir); err == nil {
			m.CreatedAt = fi.ModTime().UTC()
		}
		return m, nil
	}
	if err != nil {
		return Meta{}, metaErr(path, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return Meta{}, metaErr(path, err)
	}
	if !fi.Mode().IsRegular() {
		return Meta{}, metaErr(path, errors.New("not a regular file"))
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxMetaBytes+1))
	if err != nil {
		return Meta{}, metaErr(path, err)
	}
	if len(raw) > maxMetaBytes {
		return Meta{}, metaErr(path, errors.New("file is too large"))
	}
	var m Meta
	if err := json.Unmarshal(raw, &m); err != nil {
		return Meta{}, metaErr(path, err)
	}
	if m.Schema > SchemaVersion {
		return Meta{}, action.New(CodeMetadataInvalid,
			fmt.Sprintf("%s was written by a newer Reya Browser (schema %d)", path, m.Schema),
			"Update Reya Browser to use this profile.")
	}
	// The directory name is authoritative (a rename interrupted after the move).
	m.Name = name
	if m.Schema == 0 {
		m.Schema = SchemaVersion
	}
	if m.Engine == "" {
		m.Engine = "chrome"
	}
	if m.Keychain == "" {
		m.Keychain = KeychainMock
	}
	if m.Domains == nil {
		m.Domains = []DomainState{}
	}
	return m, nil
}

func metaErr(path string, err error) error {
	return action.Wrap(err, CodeMetadataInvalid, "cannot read "+path+": "+err.Error(),
		"Fix or remove the file; the browser data next to it is not affected.")
}

// writeMeta replaces dir/profile.json atomically (temporary file, fsync, rename), mode 0600.
func writeMeta(dir string, m Meta) error {
	m.Schema = SchemaVersion
	if m.Domains == nil {
		m.Domains = []DomainState{}
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, MetaFile), append(raw, '\n'))
}

// writeFileAtomic writes data to a new temporary file next to path and renames it over path.
// The rename replaces a symlink at path rather than following it.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return ioErr(err, "write "+path)
	}
	name := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = tmp.Close()
			_ = os.Remove(name)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return ioErr(err, "write "+path)
	}
	if _, err := tmp.Write(data); err != nil {
		return ioErr(err, "write "+path)
	}
	if err := tmp.Sync(); err != nil {
		return ioErr(err, "write "+path)
	}
	if err := tmp.Close(); err != nil {
		return ioErr(err, "write "+path)
	}
	if err := os.Rename(name, path); err != nil {
		return ioErr(err, "write "+path)
	}
	ok = true
	return nil
}
