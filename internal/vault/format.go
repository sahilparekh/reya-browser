package vault

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// On-disk names inside the vault directory.
const (
	fileVault   = "vault.json"
	fileNew     = "vault.json.new" // rotation: the re-sealed file before it replaces vault.json
	fileLock    = "vault.lock"
	fileUsage   = "usage.json"
	fileAudit   = "audit.jsonl"
	fileHead    = "head.json" // rollback anchor: highest counter and versions seen, audit head
	dirBackups  = "backups"
	tempPattern = ".tmp-*"
)

const (
	formatV1   = "reya-vault/1"
	cipherName = "xchacha20poly1305"

	maxFileSize   = 32 << 20 // refuse to parse larger vault files
	maxRecords    = 10000
	maxValueSize  = 64 << 10 // longest value accepted at add time
	maxNoteLen    = 2000
	maxScopeItems = 100
)

var (
	reVaultID = regexp.MustCompile(`^v_[0-9a-f]{12}$`)
	reKeyID   = regexp.MustCompile(`^kid_[0-9a-f]{16}$`)
)

// vaultFile is the JSON layout of vault.json. Values exist only as ciphertext.
type vaultFile struct {
	Format    string        `json:"format"`
	VaultID   string        `json:"vault_id"`
	KeyID     string        `json:"key_id"`
	Cipher    string        `json:"cipher"`
	CreatedAt time.Time     `json:"created_at"`
	AuditKey  sealedBlob    `json:"audit_key"`
	Records   []fileRecord  `json:"records"`
	Retired   []fileRetired `json:"retired"`
	// Counter increases with every write of the file. MAC authenticates the header,
	// the counter and the list of records and retired values (see fileMAC).
	Counter uint64 `json:"counter"`
	MAC     string `json:"mac,omitempty"`
}

type sealedBlob struct {
	Nonce string `json:"nonce"`
	CT    string `json:"ct"`
}

type fileRecord struct {
	Name         string    `json:"name"`
	Kind         Kind      `json:"kind"`
	Domains      []string  `json:"domains"`
	EmbedOrigins []string  `json:"embed_origins"`
	Sessions     []string  `json:"sessions"`
	Agents       []string  `json:"agents"`
	Note         string    `json:"note"`
	Version      uint64    `json:"version"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	Nonce        string    `json:"nonce"`
	CT           string    `json:"ct"`
}

type fileRetired struct {
	Name      string    `json:"name"`
	Kind      Kind      `json:"kind"`
	Version   uint64    `json:"version"`
	RetiredAt time.Time `json:"retired_at"`
	Nonce     string    `json:"nonce"`
	CT        string    `json:"ct"`
}

// parseVaultFile decodes and validates the structure of vault.json. Header problems
// make the whole file corrupt. Record-level problems (a bad pattern, a bad nonce) are
// left to decodeRecord, so one damaged record never hides the others.
func parseVaultFile(data []byte) (*vaultFile, error) {
	if len(data) > maxFileSize {
		return nil, newErr(CodeCorrupt, "vault file is too large")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var f vaultFile
	if err := dec.Decode(&f); err != nil {
		return nil, corruptf("vault file is not valid JSON for this format")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, corruptf("unexpected data after the vault document")
	}
	switch {
	case f.Format != formatV1:
		return nil, corruptf("unknown vault format")
	case f.Cipher != cipherName:
		return nil, corruptf("unknown vault cipher")
	case !reVaultID.MatchString(f.VaultID):
		return nil, corruptf("invalid vault id")
	case !reKeyID.MatchString(f.KeyID):
		return nil, corruptf("invalid key id")
	case len(f.Records) > maxRecords || len(f.Retired) > maxRecords:
		return nil, corruptf("too many records")
	}
	if _, _, err := f.AuditKey.decode(); err != nil {
		return nil, corruptf("invalid audit key blob")
	}
	return &f, nil
}

func corruptf(msg string) error { return newErr(CodeCorrupt, msg) }

func (b sealedBlob) decode() (nonce, ct []byte, err error) {
	nonce, err = base64.StdEncoding.DecodeString(b.Nonce)
	if err != nil || len(nonce) != chacha20poly1305.NonceSizeX {
		return nil, nil, errors.New("bad nonce")
	}
	ct, err = base64.StdEncoding.DecodeString(b.CT)
	if err != nil || len(ct) < chacha20poly1305.Overhead || len(ct) > maxValueSize+chacha20poly1305.Overhead+1024 {
		return nil, nil, errors.New("bad ciphertext")
	}
	return nonce, ct, nil
}

func encodeBlob(nonce, ct []byte) sealedBlob {
	return sealedBlob{Nonce: base64.StdEncoding.EncodeToString(nonce), CT: base64.StdEncoding.EncodeToString(ct)}
}

// decodeRecord turns a file record into memory form. Any error marks the record as
// unreadable; it never aborts loading of the others.
func decodeRecord(fr *fileRecord) (*record, error) {
	if !ValidName(fr.Name) {
		return nil, errors.New("invalid name")
	}
	if !fr.Kind.Valid() {
		return nil, errors.New("invalid kind")
	}
	r := &record{meta: meta{
		name: fr.Name, kind: fr.Kind, note: fr.Note, version: fr.Version,
		created: fr.CreatedAt, updated: fr.UpdatedAt,
	}}
	var err error
	if r.domains, err = ParsePatterns(fr.Domains); err != nil {
		return r, err
	}
	if r.embed, err = ParsePatterns(fr.EmbedOrigins); err != nil {
		return r, err
	}
	if r.sessions, err = validateGlobs(fr.Sessions, "session"); err != nil {
		return r, err
	}
	if r.agents, err = validateGlobs(fr.Agents, "agent"); err != nil {
		return r, err
	}
	// Stored lists must already be canonical. A list that only becomes valid after
	// normalization was not written by us; the AAD check would fail anyway.
	if !slicesEqual(patternStrings(r.domains), fr.Domains) || !slicesEqual(patternStrings(r.embed), fr.EmbedOrigins) ||
		!slicesEqual(r.sessions, fr.Sessions) || !slicesEqual(r.agents, fr.Agents) {
		return r, errors.New("scope lists are not canonical")
	}
	if r.nonce, r.ct, err = (sealedBlob{Nonce: fr.Nonce, CT: fr.CT}).decode(); err != nil {
		return r, err
	}
	return r, nil
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func encodeRecord(r *record) fileRecord {
	return fileRecord{
		Name: r.name, Kind: r.kind,
		Domains: nonNil(patternStrings(r.domains)), EmbedOrigins: nonNil(patternStrings(r.embed)),
		Sessions: nonNil(r.sessions), Agents: nonNil(r.agents),
		Note: r.note, Version: r.version,
		CreatedAt: r.created.UTC(), UpdatedAt: r.updated.UTC(),
		Nonce: base64.StdEncoding.EncodeToString(r.nonce), CT: base64.StdEncoding.EncodeToString(r.ct),
	}
}

func nonNil(xs []string) []string {
	if xs == nil {
		return []string{}
	}
	return xs
}

func encodeVaultFile(f *vaultFile) ([]byte, error) {
	if f.Records == nil {
		f.Records = []fileRecord{}
	}
	if f.Retired == nil {
		f.Retired = []fileRetired{}
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// writeFileAtomic writes data to path through a private temp file in the same
// directory: write, fsync, rename over path, fsync the directory. A crash leaves
// either the old or the new file, never a mix. With durable false the fsyncs are
// skipped (cosmetic files such as usage.json): the rename still keeps it whole.
func writeFileAtomic(path string, data []byte, durable bool) (err error) {
	dir := filepath.Dir(path)
	f, err := osperm.CreateTempPrivate(dir, tempPattern)
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if _, err = f.Write(data); err != nil {
		return err
	}
	if durable {
		if err = f.Sync(); err != nil {
			return err
		}
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = osperm.Replace(tmp, path); err != nil {
		return err
	}
	if !durable {
		return nil
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	if handled, err := syncDirOS(dir); handled {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// removeTemps deletes temp files left by an interrupted atomic write.
func removeTemps(dir string) {
	matches, _ := filepath.Glob(filepath.Join(dir, tempPattern))
	for _, m := range matches {
		os.Remove(m)
	}
}

// currentUID returns the uid that must own vault files. Tests replace it.
var currentUID = os.Getuid

// ensurePrivateDir creates dir (0700) if needed and checks that it belongs to us and
// is not readable by others, tightening it with a warning when it is.
func ensurePrivateDir(dir string, log *slog.Logger) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return wrapErr(err, CodePermissions, "cannot create the vault directory")
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return wrapErr(err, CodePermissions, "cannot stat the vault directory")
	}
	if !fi.IsDir() {
		return newErr(CodePermissions, "the vault path is not a directory")
	}
	return checkPrivate(dir, fi, 0o700, log)
}

// checkPrivateFile checks a vault file that must be a regular file owned by us with
// no group or other permissions. A symlink is refused: it could redirect reads or
// writes outside the vault. It is a pre-check only (it keeps a FIFO from blocking an
// open); openPrivateFile repeats the checks on the open descriptor.
func checkPrivateFile(path string, log *slog.Logger) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return newErr(CodePermissions, fmt.Sprintf("%s is not a regular file", filepath.Base(path)))
	}
	return checkPrivate(path, fi, 0o600, log)
}

// openPrivateFile opens a vault file without following a final symlink
// (O_NOFOLLOW, so O_CREATE never creates a file at a symlink's target), then checks
// the open descriptor itself, so nothing can be swapped between check and use: a
// regular file, owned by us, with no group or other permissions (tightened with a
// warning). A missing file returns an error matching fs.ErrNotExist.
func openPrivateFile(path string, flag int, log *slog.Logger) (*os.File, error) {
	if fi, err := os.Lstat(path); err == nil && !fi.Mode().IsRegular() {
		return nil, newErr(CodePermissions, fmt.Sprintf("%s is not a regular file", filepath.Base(path)))
	}
	f, err := osperm.OpenFilePrivate(path, flag) // never follows a final link; created private
	if err != nil {
		if isSymlinkLoop(err) {
			return nil, newErr(CodePermissions, fmt.Sprintf("%s is a symbolic link", filepath.Base(path)))
		}
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, wrapErr(err, CodePermissions, "cannot stat "+filepath.Base(path))
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, newErr(CodePermissions, fmt.Sprintf("%s is not a regular file", filepath.Base(path)))
	}
	if handled, err := privateOS(path, f, fi, log); handled {
		if err != nil {
			f.Close()
			return nil, err
		}
		return f, nil
	}
	uid, ok := fileOwner(fi)
	if !ok {
		f.Close()
		return nil, newErr(CodePermissions, "cannot determine the owner of vault files on this system")
	}
	if int(uid) != currentUID() {
		f.Close()
		return nil, newErr(CodePermissions, fmt.Sprintf("%s is owned by another user", filepath.Base(path)))
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := f.Chmod(0o600); err != nil {
			f.Close()
			return nil, wrapErr(err, CodePermissions, fmt.Sprintf("cannot restrict permissions of %s", filepath.Base(path)))
		}
		log.Warn("vault: tightened permissions that were too open",
			"path", path, "was", fi.Mode().Perm().String(), "now", "-rw-------")
	}
	return f, nil
}

// readPrivateFile reads a whole vault file through openPrivateFile, refusing files
// larger than limit.
func readPrivateFile(path string, limit int64, log *slog.Logger) ([]byte, os.FileInfo, error) {
	f, err := openPrivateFile(path, os.O_RDONLY, log)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if fi.Size() > limit {
		return nil, nil, corruptf(filepath.Base(path) + " is too large")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) > limit {
		return nil, nil, corruptf(filepath.Base(path) + " is too large")
	}
	return data, fi, nil
}

func checkPrivate(path string, fi os.FileInfo, want os.FileMode, log *slog.Logger) error {
	if handled, err := privateOS(path, nil, fi, log); handled {
		return err
	}
	uid, ok := fileOwner(fi)
	if !ok {
		return newErr(CodePermissions, "cannot determine the owner of vault files on this system")
	}
	if int(uid) != currentUID() {
		return newErr(CodePermissions, fmt.Sprintf("%s is owned by another user", filepath.Base(path)))
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(path, want); err != nil {
			return wrapErr(err, CodePermissions, fmt.Sprintf("cannot restrict permissions of %s", filepath.Base(path)))
		}
		log.Warn("vault: tightened permissions that were too open",
			"path", path, "was", fi.Mode().Perm().String(), "now", want.String())
	}
	return nil
}

// isInside reports whether path is dir or below it, after resolving symlinks.
func isInside(path, dir string) bool {
	p, err := filepath.EvalSymlinks(path)
	if err != nil {
		p = filepath.Clean(path)
	}
	d, err := filepath.EvalSymlinks(dir)
	if err != nil {
		d = filepath.Clean(dir)
	}
	p, _ = filepath.Abs(p)
	d, _ = filepath.Abs(d)
	rel, err := filepath.Rel(d, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
