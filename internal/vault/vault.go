// Package vault is Reya Browser's secrets vault: an encrypted store of credentials
// that agents can use by name but never read.
//
// Values are sealed per record with XChaCha20-Poly1305. Each record's name, kind and
// scope (allowed domains, embedding origins, sessions, agents) are bound to its
// ciphertext as additional data, so editing the file to widen a secret's scope makes
// that record fail to decrypt. A file MAC binds the records of one write together,
// and head.json remembers the newest versions and audit row, so replaying an older
// copy of the file or cutting the audit log is noticed (see anchor for the limits).
// The master key comes from the environment, a key file, or the OS keyring, and
// never lives in the data directory.
//
// A value leaves the vault only through Resolve (and Expand, built on it), which
// checks the frame origins, session and agent of the use and writes an audit row.
// Everything else returns metadata. A Masker built from all stored values replaces
// any value (and its common encodings) in text that flows back to an agent.
package vault

import (
	"bytes"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/action"
)

const (
	// RetiredTTL is how long a replaced or deleted value is still masked. A running
	// page or a stale log line may still carry it.
	RetiredTTL = 24 * time.Hour
	// backupTTL is how long backups made before key rotation are kept.
	backupTTL = 7 * 24 * time.Hour
	// refreshInterval bounds how often read paths stat vault.json for outside changes.
	refreshInterval = time.Second
)

// Actor says who caused a vault change or use.
type Actor string

// Actors.
const (
	ActorAgent     Actor = "agent"
	ActorCLI       Actor = "human:cli"
	ActorDashboard Actor = "human:dashboard"
	ActorSystem    Actor = "system"
)

// Action is how a resolved value is used.
type Action string

// Actions.
const (
	ActionType      Action = "type"
	ActionFill      Action = "fill"
	ActionTOTP      Action = "totp"
	ActionBasicAuth Action = "basic_auth"
	// ActionProxyAuth is a login handed to a session's upstream proxy, never typed into a page.
	ActionProxyAuth Action = "proxy_auth"
)

// Options configures Open.
type Options struct {
	// Sources are asked for the master key, in priority order. Every source that
	// answers must hold the same key. See DefaultKeySources.
	Sources []KeySource
	// Create makes Open create a new vault when the directory holds none.
	Create bool
	// Scratch marks a vault outside the configured data directory (tests, throwaway
	// sessions). Writable sources (the OS keyring) are never asked or written; a new
	// scratch vault without another key source gets a key that lives only in memory.
	Scratch bool
	// ReadOnly opens the vault under a shared lock and refuses every write.
	ReadOnly bool
	// DataDir is the application data directory; key files inside it are refused.
	// Defaults to the parent of the vault directory.
	DataDir string
	// Logger receives warnings (paths, names and codes only). Defaults to slog.Default().
	Logger *slog.Logger
	// Now overrides the clock.
	Now func() time.Time
}

// meta is the in-memory metadata of a record.
type meta struct {
	name     string
	kind     Kind
	domains  []Pattern
	embed    []Pattern
	sessions []string
	agents   []string
	note     string
	version  uint64
	created  time.Time
	updated  time.Time
}

type record struct {
	meta
	nonce, ct []byte
	readable  bool
	// stale: the record authenticates but its version is below the highest this
	// vault has written for the name, so it comes from an older copy of the file. It
	// is masked but never released, and its metadata is not carried forward.
	stale bool
	raw   fileRecord // as read from disk; written back unchanged while unreadable
	// since is the count OnValue's begin answered when this value was stored by this process
	// (zero for a value read from the file at start). It is kept in memory only.
	since uint64
}

type retiredRec struct {
	name      string
	kind      Kind
	version   uint64
	retiredAt time.Time
	nonce, ct []byte
	since     uint64 // as record.since, for the value while it was current
	// scoped, domains and embed are the scope the value had while it was current. They are
	// kept in memory only: a value read back from the file has none.
	scoped         bool
	domains, embed []Pattern
}

type fileStamp struct {
	mod  time.Time
	size int64
}

// Vault is an open vault. It is safe for concurrent use. One process owns a vault
// at a time (an advisory lock on vault.lock); read-only openers share the lock.
type Vault struct {
	dir      string
	dataDir  string
	log      *slog.Logger
	now      func() time.Time
	readOnly bool
	scratch  bool
	sources  []KeySource
	store    WritableKeySource
	lockF    *os.File

	mu           sync.RWMutex
	closed       bool
	vaultID      string
	createdAt    time.Time
	keys         *keySet
	keySource    string // names of the sources that answered
	keyFromStore bool   // the key came from the writable source alone
	auditKey     []byte
	records      map[string]*record
	junk         []fileRecord // records whose name is invalid or duplicated; kept on disk untouched
	retired      []*retiredRec
	stamp        fileStamp
	lastCheck    atomic.Int64 // unix nanos of the last outside-change check
	counter      uint64       // write counter of the file the in-memory state was last saved as
	anchor       *anchor      // rollback anchor (head.json)

	gen   atomic.Uint64
	audit *auditLog
	usage *usageStore

	totp TOTPFunc // GenerateTOTP unless SetTOTP replaced it; guarded by mu

	// onValue, when set (OnValue), is called by Put before a value is stored; guarded by mu.
	onValue func() (since uint64, stored func())

	maskMu     sync.Mutex
	mask       *MaskTable
	maskGen    uint64
	maskExpiry time.Time

	// fault, when set by tests, is called after each key rotation step; a non-nil
	// result aborts the rotation there, as a crash would.
	fault func(step int) error
}

var errClosed = newErr(CodeKeyUnavailable, "the vault is closed")

// String describes the vault by its directory only; it never walks the struct,
// which holds key material.
func (v *Vault) String() string {
	if v == nil {
		return "vault.Vault(nil)"
	}
	return "vault.Vault{" + v.dir + "}"
}

// GoString implements fmt.GoStringer like String.
func (v *Vault) GoString() string { return v.String() }

// Format implements fmt.Formatter so every verb (%v, %+v, %#v, %x) prints String.
func (v *Vault) Format(f fmt.State, _ rune) { io.WriteString(f, v.String()) }

// Open opens (or with Options.Create, creates) the vault in dir.
func Open(dir string, opts Options) (*Vault, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	v := &Vault{
		dir:      dir,
		dataDir:  opts.DataDir,
		log:      opts.Logger,
		now:      opts.Now,
		readOnly: opts.ReadOnly,
		scratch:  opts.Scratch,
		records:  map[string]*record{},
		totp:     GenerateTOTP,
	}
	if v.dataDir == "" {
		v.dataDir = filepath.Dir(dir)
	}
	if v.log == nil {
		v.log = slog.Default()
	}
	if v.now == nil {
		v.now = time.Now
	}
	for _, s := range opts.Sources {
		if s == nil {
			continue
		}
		if w, ok := s.(WritableKeySource); ok {
			if opts.Scratch {
				continue // scratch vaults never touch the host keyring
			}
			if v.store == nil {
				v.store = w
			}
		}
		v.sources = append(v.sources, s)
	}

	if err := ensurePrivateDir(dir, v.log); err != nil {
		return nil, err
	}
	if err := v.acquireLock(); err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			v.releaseLock()
		}
	}()
	if !v.readOnly {
		removeTemps(dir)
	}

	f, st, err := v.readVaultFile(filepath.Join(dir, fileVault))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if !opts.Create {
			return nil, newErr(CodeNotFound, "no vault in this directory")
		}
		if v.readOnly {
			return nil, newErr(CodeReadOnly, "cannot create a vault read-only")
		}
		if err := v.create(); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		master, f2, names, fromStore, err := v.unlock(f)
		if err != nil {
			return nil, err
		}
		if f2 != f { // an interrupted rotation was completed; re-stat
			f = f2
			st, _ = statFile(filepath.Join(dir, fileVault))
		}
		keys, err := deriveKeys(master, f.VaultID)
		wipe(master)
		if err != nil {
			return nil, err
		}
		v.keySource, v.keyFromStore = names, fromStore
		v.install(f, keys, st)
	}

	if v.audit, err = openAudit(dir, v.auditKey, v.readOnly, v.log, v.anchor); err != nil {
		return nil, err
	}
	v.usage = loadUsage(filepath.Join(dir, fileUsage), v.log)
	if !v.readOnly {
		v.pruneBackups()
	}
	v.lastCheck.Store(v.now().UnixNano())
	ok = true
	return v, nil
}

func (v *Vault) acquireLock() error {
	path := filepath.Join(v.dir, fileLock)
	f, err := openPrivateFile(path, os.O_RDWR|os.O_CREATE, v.log)
	if err != nil {
		return wrapErr(err, CodePermissions, "cannot open the vault lock file")
	}
	if err := lockFile(f, !v.readOnly); err != nil {
		f.Close()
		if errors.Is(err, errLocked) {
			return newErr(CodeBusy, "another process has the vault open")
		}
		return wrapErr(err, CodePermissions, "cannot lock the vault")
	}
	v.lockF = f
	return nil
}

func (v *Vault) releaseLock() {
	if v.lockF != nil {
		unlockFile(v.lockF)
		v.lockF.Close()
		v.lockF = nil
	}
}

// Close releases the vault. Further calls fail.
func (v *Vault) Close() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return nil
	}
	// Build the mask table one last time and keep it: a Masker handed out earlier
	// goes on masking the values it knew (failing closed) after Close.
	v.tableLocked()
	v.closed = true
	var err error
	if v.audit != nil {
		err = v.audit.close()
	}
	if v.anchor != nil {
		v.anchor.close()
	}
	wipe(v.auditKey)
	v.auditKey = nil
	v.keys = nil
	v.releaseLock()
	return err
}

func statFile(path string) (fileStamp, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, err
	}
	return fileStamp{mod: fi.ModTime(), size: fi.Size()}, nil
}

// readVaultFile checks, reads and parses a vault file. A missing file returns an
// error matching fs.ErrNotExist.
func (v *Vault) readVaultFile(path string) (*vaultFile, fileStamp, error) {
	data, fi, err := readPrivateFile(path, maxFileSize, v.log)
	if err != nil {
		return nil, fileStamp{}, err
	}
	vf, err := parseVaultFile(data)
	if err != nil {
		return nil, fileStamp{}, err
	}
	return vf, fileStamp{mod: fi.ModTime(), size: fi.Size()}, nil
}

// create makes a new vault: a fresh vault id, a key from the first answering
// read-only source, else a new key stored in the keyring (or kept in memory for a
// scratch vault), and an empty vault.json.
func (v *Vault) create() error {
	vaultID := "v_" + randomHex(6)
	answers, err := v.askSources(vaultID)
	if err != nil {
		return err
	}
	var master []byte
	switch {
	case len(answers) > 0:
		master = answers[0].key
		v.keySource = answerNames(answers)
		for _, a := range answers[1:] {
			wipe(a.key)
		}
	case v.scratch:
		master = newKey()
		v.keySource = "memory"
	case v.store != nil:
		master = newKey()
		if err := v.store.Store(vaultID, SlotCurrent, master); err != nil {
			wipe(master)
			return wrapErr(err, CodeKeyUnavailable,
				"no key source can hold a new vault key: the OS keyring is not available. "+
					"Put a key in a file outside the data directory (`umask 077; openssl rand -base64 32 > FILE`) and set REYA_BROWSER_VAULT_KEY_FILE=FILE, or set REYA_BROWSER_VAULT_KEY to the key itself")
		}
		v.keySource, v.keyFromStore = v.store.Name(), true
	default:
		return newErr(CodeKeyUnavailable,
			"no key source is configured for a new vault. "+
				"Put a key in a file outside the data directory (`umask 077; openssl rand -base64 32 > FILE`) and set REYA_BROWSER_VAULT_KEY_FILE=FILE, or set REYA_BROWSER_VAULT_KEY to the key itself")
	}
	keys, err := deriveKeys(master, vaultID)
	wipe(master)
	if err != nil {
		return err
	}
	now := v.now().UTC()
	auditKey := newKey()
	nonce, ct := keys.seal(auditKey, auditKeyAAD(vaultID))
	f := &vaultFile{
		Format: formatV1, VaultID: vaultID, KeyID: keys.keyID, Cipher: cipherName,
		CreatedAt: now, AuditKey: encodeBlob(nonce, ct), Counter: 1,
	}
	f.MAC = fileMAC(auditKey, f)
	data, err := encodeVaultFile(f)
	if err != nil {
		return err
	}
	path := filepath.Join(v.dir, fileVault)
	if err := writeFileAtomic(path, data, true); err != nil {
		return wrapErr(err, CodePermissions, "cannot write the vault file")
	}
	st, _ := statFile(path)
	v.vaultID, v.createdAt, v.keys, v.auditKey, v.stamp, v.counter = vaultID, now, keys, auditKey, st, f.Counter
	// A new vault starts a new anchor, replacing any head.json left by a vault that
	// used this directory before.
	v.anchor = &anchor{path: filepath.Join(v.dir, fileHead), key: macKey(auditKey, vaultID, infoHeadMAC),
		vaultID: vaultID, log: v.log, versions: map[string]uint64{}}
	if err := v.anchor.raise(f.Counter, nil); err != nil {
		return wrapErr(err, CodePermissions, "cannot write head.json")
	}
	v.gen.Add(1)
	return nil
}

// install replaces the in-memory state with the content of f, checking each record.
func (v *Vault) install(f *vaultFile, keys *keySet, st fileStamp) {
	var auditKey []byte
	if nonce, ct, err := f.AuditKey.decode(); err == nil {
		if ak, err := keys.open(nonce, ct, auditKeyAAD(f.VaultID)); err == nil {
			auditKey = ak
		}
	}
	if auditKey == nil {
		v.log.Error("vault: the audit key does not authenticate; secret use is refused until the vault is repaired")
	}

	if auditKey != nil && !hmac.Equal([]byte(fileMAC(auditKey, f)), []byte(f.MAC)) {
		v.log.Warn("vault: vault.json does not carry a valid file MAC: it was edited outside reya-browser, " +
			"or written by an older version; records are still checked one by one")
	}
	a, found := loadAnchor(v.dir, f.VaultID, auditKey, v.readOnly, v.log)
	if found && f.Counter < a.counter {
		v.log.Error("vault: vault.json is older than the last version this vault wrote (it was rolled back); " +
			"records older than the versions last seen are not used")
	}

	records := make(map[string]*record, len(f.Records))
	var junk []fileRecord
	for i := range f.Records {
		fr := f.Records[i]
		r, err := decodeRecord(&fr)
		if r == nil || records[r.name] != nil {
			v.log.Warn("vault: ignoring a record with an invalid or duplicate name", "index", i)
			junk = append(junk, fr)
			continue
		}
		r.raw = fr
		if err == nil {
			if pt, err := keys.open(r.nonce, r.ct, recordAAD(f.VaultID, &r.meta)); err == nil {
				r.readable = true
				wipe(pt)
			}
		}
		if !r.readable {
			v.log.Warn("vault: record cannot be decrypted; its value is not used or masked", "name", r.name)
		} else if r.version < a.versions[r.name] {
			r.stale = true
			v.log.Error("vault: record is older than the version last seen (vault.json was rolled back); "+
				"it stays masked but is not used until added again", "name", r.name)
		}
		records[r.name] = r
	}
	var retired []*retiredRec
	for i := range f.Retired {
		fr := f.Retired[i]
		nonce, ct, err := (sealedBlob{Nonce: fr.Nonce, CT: fr.CT}).decode()
		if err != nil || !ValidName(fr.Name) || !fr.Kind.Valid() {
			continue
		}
		rr := &retiredRec{name: fr.Name, kind: fr.Kind, version: fr.Version, retiredAt: fr.RetiredAt, nonce: nonce, ct: ct}
		if pt, err := keys.open(nonce, ct, retiredAAD(f.VaultID, rr)); err == nil {
			wipe(pt)
			retired = append(retired, rr)
		}
	}
	wipe(v.auditKey)
	v.vaultID, v.createdAt, v.keys, v.auditKey = f.VaultID, f.CreatedAt, keys, auditKey
	v.records, v.junk, v.retired, v.stamp = records, junk, retired, st
	v.counter = max(f.Counter, a.counter)
	if v.anchor != nil {
		v.anchor.close()
	}
	v.anchor = a
	if err := a.raise(v.counter, liveVersions(records)); err != nil {
		v.log.Warn("vault: cannot write head.json", "code", string(action.CodeOf(err)))
	}
	if v.audit != nil {
		v.audit.setKey(auditKey)
	}
	v.gen.Add(1)
}

// buildFile serializes the in-memory state.
func (v *Vault) buildFile() *vaultFile {
	f := &vaultFile{
		Format: formatV1, VaultID: v.vaultID, KeyID: v.keys.keyID, Cipher: cipherName, CreatedAt: v.createdAt.UTC(),
	}
	if v.auditKey != nil {
		nonce, ct := v.keys.seal(v.auditKey, auditKeyAAD(v.vaultID))
		f.AuditKey = encodeBlob(nonce, ct)
	}
	for _, name := range v.sortedNames() {
		r := v.records[name]
		if r.readable {
			f.Records = append(f.Records, encodeRecord(r))
		} else {
			f.Records = append(f.Records, r.raw)
		}
	}
	f.Records = append(f.Records, v.junk...)
	cutoff := v.now().Add(-RetiredTTL)
	for _, rr := range v.retired {
		if rr.retiredAt.After(cutoff) {
			f.Retired = append(f.Retired, fileRetired{
				Name: rr.name, Kind: rr.kind, Version: rr.version, RetiredAt: rr.retiredAt.UTC(),
				Nonce: encodeBlob(rr.nonce, rr.ct).Nonce, CT: encodeBlob(rr.nonce, rr.ct).CT,
			})
		}
	}
	return f
}

// persistLocked writes the in-memory state to vault.json. Caller holds v.mu.
func (v *Vault) persistLocked() error {
	if v.auditKey == nil {
		return newErr(CodeCorrupt, "the vault's audit key is unreadable; restore the vault from a backup")
	}
	f := v.buildFile()
	v.sealFile(f)
	data, err := encodeVaultFile(f)
	if err != nil {
		return err
	}
	path := filepath.Join(v.dir, fileVault)
	if err := writeFileAtomic(path, data, true); err != nil {
		return wrapErr(err, CodePermissions, "cannot write the vault file")
	}
	v.stamp, _ = statFile(path)
	v.counter = f.Counter
	v.raiseAnchorLocked()
	v.gen.Add(1)
	return nil
}

// sealFile sets the next write counter and the file MAC. Caller holds v.mu.
func (v *Vault) sealFile(f *vaultFile) {
	f.Counter = v.counter + 1
	f.MAC = fileMAC(v.auditKey, f)
}

// raiseAnchorLocked records the saved state in head.json (after vault.json, so a
// crash in between leaves the file ahead of the anchor, never behind it).
func (v *Vault) raiseAnchorLocked() {
	if err := v.anchor.raise(v.counter, liveVersions(v.records)); err != nil {
		v.log.Warn("vault: cannot write head.json; rollback detection may miss this change", "code", string(action.CodeOf(err)))
	}
}

// liveVersions returns the versions of the records that authenticate.
func liveVersions(records map[string]*record) map[string]uint64 {
	out := make(map[string]uint64, len(records))
	for n, r := range records {
		if r.readable {
			out[n] = r.version
		}
	}
	return out
}

// nextVersion is the version for a new write of name: above every version this
// vault has seen for it, deleted or rolled-back ones included.
func (v *Vault) nextVersion(name string, cur uint64) uint64 {
	return max(cur, v.anchor.highest(name)) + 1
}

func (v *Vault) sortedNames() []string {
	names := make([]string, 0, len(v.records))
	for n := range v.records {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// refreshLocked checks whether vault.json changed on disk behind our back. Nobody
// else may write it while we hold the lock, so a change is tampering or a manual
// edit: it is never loaded (an unauthenticated change must not alter what is used
// or stop a known value from being masked). The in-memory state stays the last good
// one and the next change overwrites the file with it. Caller holds v.mu.
func (v *Vault) refreshLocked() error {
	if v.closed {
		return errClosed
	}
	st, err := statFile(filepath.Join(v.dir, fileVault))
	v.lastCheck.Store(v.now().UnixNano())
	if err == nil && st == v.stamp {
		return nil
	}
	v.log.Warn("vault: vault.json changed on disk while this process holds the vault; " +
		"the change is ignored and will be overwritten by the next change")
	v.stamp = st
	return nil
}

// maybeRefresh is the cheap read-path variant: at most one stat per refreshInterval.
func (v *Vault) maybeRefresh() {
	if v.now().UnixNano()-v.lastCheck.Load() < int64(refreshInterval) {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return
	}
	if err := v.refreshLocked(); err != nil {
		v.log.Warn("vault: cannot reload the vault file; serving the last good state", "code", string(action.CodeOf(err)))
	}
}

// Generation increases whenever the set of stored values may have changed.
func (v *Vault) Generation() uint64 { return v.gen.Load() }

// OnValue sets what Put calls when a value is about to be stored (added, or put in place of
// an older one): begin runs before the value is where the mask can find it, and the function
// it returns once it is there, or once the write failed. Both run with the vault's lock held
// and must not call the vault. It is called for every value, whatever the value is. begin
// also answers since, a count the caller keeps for the value (the clock of known values,
// package epoch): the mask tells it with every hit of that value (Hit.Since), for as long as
// this process masks it, so that what was made before the value was known can be told from
// what was made after. One function is kept; nil removes it.
func (v *Vault) OnValue(begin func() (since uint64, stored func())) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.onValue = begin
}

// ScopeUpdate changes a secret's metadata. Nil fields keep their current value, so a
// value rotation never silently widens or narrows a secret.
type ScopeUpdate struct {
	Domains      *[]string // allowed domain patterns
	AnyDomain    bool      // allow any domain (stored as "*"); Domains must be nil, empty or ["*"]
	EmbedOrigins *[]string // extra origins allowed as ancestor frames
	Sessions     *[]string // session names or globs, or profile:NAME; empty = any
	Agents       *[]string // agent token labels or globs; empty = any
	Note         *string
}

// StringList returns a pointer to xs, for ScopeUpdate fields.
func StringList(xs ...string) *[]string {
	if xs == nil {
		xs = []string{}
	}
	return &xs
}

// PutRequest adds a secret or replaces its value.
type PutRequest struct {
	Name  string // normalized with NormalizeName
	Kind  Kind   // "" keeps the current kind; new secrets default to password
	Value []byte // copied; the caller wipes its own buffer
	Scope ScopeUpdate
	Actor Actor
}

// PutResult describes the stored secret.
type PutResult struct {
	Meta     Meta
	Created  bool
	Warnings []string
}

// Put adds a secret, or replaces the value of an existing one (value rotation). The
// old value is kept for RetiredTTL for masking only; it can no longer be resolved.
func (v *Vault) Put(req PutRequest) (PutResult, error) {
	if v.readOnly {
		return PutResult{}, newErr(CodeReadOnly, "the vault is open read-only")
	}
	name, err := NormalizeName(req.Name)
	if err != nil {
		return PutResult{}, err
	}
	if err := validateValue(req.Value); err != nil {
		return PutResult{}, err
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.refreshLocked(); err != nil {
		return PutResult{}, err
	}
	now := v.now().UTC()
	old := v.records[name]
	var m meta
	created := old == nil
	switch {
	case old != nil && old.readable && !old.stale:
		m = old.meta
		m.domains, m.embed = slices.Clone(m.domains), slices.Clone(m.embed)
		m.sessions, m.agents = slices.Clone(m.sessions), slices.Clone(m.agents)
		m.version = v.nextVersion(name, m.version)
	case old != nil:
		// The stored metadata failed authentication, or comes from a rolled-back
		// file, and may be wider than what the user last set: start from nothing, so
		// the human must restate it.
		m = meta{name: name, created: now, version: v.nextVersion(name, max(old.version, old.raw.Version))}
	default:
		m = meta{name: name, created: now, version: v.nextVersion(name, 0)}
	}
	m.updated = now
	switch {
	case req.Kind != "":
		if !req.Kind.Valid() {
			return PutResult{}, newErr(CodeValueInvalid, "unknown secret kind")
		}
		m.kind = req.Kind
	case m.kind == "":
		m.kind = KindPassword
	}
	if err := applyScope(&m, req.Scope); err != nil {
		return PutResult{}, err
	}
	if err := validateForKind(m.kind, req.Value); err != nil {
		return PutResult{}, err
	}

	// From here on the mask may come to know a value it did not know: whoever keeps what was
	// captured without it is told before the value is stored, and again once it is.
	var since uint64
	if v.onValue != nil {
		s, stored := v.onValue()
		since = s
		defer stored()
	}
	prevRetired := v.retired
	if old != nil && old.readable {
		if err := v.retireLocked(old, now); err != nil {
			return PutResult{}, err
		}
	}
	nr := &record{meta: m, readable: true, since: since}
	nr.nonce, nr.ct = v.keys.seal(req.Value, recordAAD(v.vaultID, &nr.meta))
	v.records[name] = nr
	if err := v.persistLocked(); err != nil {
		if old != nil {
			v.records[name] = old
		} else {
			delete(v.records, name)
		}
		v.retired = prevRetired
		return PutResult{}, err
	}
	ev := AuditAdd
	if !created {
		ev = AuditRotateValue
	}
	v.auditLocked(AuditEntry{Event: ev, Name: name, Kind: m.kind, Actor: req.Actor, Result: "ok"})
	res := PutResult{Meta: v.metaLocked(nr), Created: created}
	switch n := maskLen(req.Value); {
	case n < minMaskRunes:
		res.Warnings = append(res.Warnings, "the value is too short to mask: it may appear in agent output")
	case n < minSubstringRunes:
		res.Warnings = append(res.Warnings, "the value is short: it is masked only where it stands alone as a word")
	}
	if m.kind.NeedsDomains() && len(m.domains) == 1 && m.domains[0].IsAny() {
		res.Warnings = append(res.Warnings, "the secret may be used on any site")
	}
	if why := WeakOf(m.kind, req.Value); why != "" {
		res.Warnings = append(res.Warnings, WeakWarning(name, why))
	}
	return res, nil
}

// WeakOf is WeakValue for a secret of the given kind: a user name is not a secret to guess and
// a TOTP seed is not typed, so neither is judged; of a basic-auth pair the password is.
func WeakOf(kind Kind, value []byte) string {
	switch kind {
	case KindUsername, KindTOTPSeed:
		return ""
	case KindBasicAuth:
		if _, p, err := splitBasicAuth(value); err == nil {
			return WeakValue(p)
		}
	}
	return WeakValue(value)
}

// retireLocked moves r's current value to the retired list, re-sealed for masking only.
func (v *Vault) retireLocked(r *record, now time.Time) error {
	pt, err := v.keys.open(r.nonce, r.ct, recordAAD(v.vaultID, &r.meta))
	if err != nil {
		return newErr(CodeCorrupt, "secret "+r.name+" cannot be decrypted")
	}
	defer wipe(pt)
	rr := &retiredRec{name: r.name, kind: r.kind, version: r.version, retiredAt: now, since: r.since,
		scoped: true, domains: slices.Clone(r.domains), embed: slices.Clone(r.embed)}
	rr.nonce, rr.ct = v.keys.seal(pt, retiredAAD(v.vaultID, rr))
	cutoff := now.Add(-RetiredTTL)
	kept := make([]*retiredRec, 0, len(v.retired)+1)
	for _, x := range v.retired {
		if x.retiredAt.After(cutoff) {
			kept = append(kept, x)
		}
	}
	v.retired = append(kept, rr)
	return nil
}

// KnownScope is the scope of one value that is masked under a name.
type KnownScope struct {
	Domains, Embed []Pattern
	// Unguessable is [Unguessable] of the value.
	Unguessable bool
}

// KnownScopes returns the scope of every value masked under name: the current one, and those
// replaced or deleted within [RetiredTTL]. A value whose scope cannot be told has an empty one,
// which allows no site.
func (v *Vault) KnownScopes(name string) []KnownScope {
	name, err := NormalizeName(name)
	if err != nil {
		return nil
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.closed || v.keys == nil {
		return nil
	}
	var out []KnownScope
	add := func(told bool, kind Kind, nonce, ct, aad []byte, domains, embed []Pattern) {
		var k KnownScope
		if pt, err := v.keys.open(nonce, ct, aad); told && err == nil {
			k = KnownScope{Domains: slices.Clone(domains), Embed: slices.Clone(embed), Unguessable: Unguessable(kind, pt)}
			wipe(pt)
		}
		out = append(out, k)
	}
	if r := v.records[name]; r != nil {
		add(r.readable && !r.stale, r.kind, r.nonce, r.ct, recordAAD(v.vaultID, &r.meta), r.domains, r.embed)
	}
	cutoff := v.now().UTC().Add(-RetiredTTL)
	for _, rr := range v.retired {
		if rr.name == name && rr.retiredAt.After(cutoff) {
			add(rr.scoped, rr.kind, rr.nonce, rr.ct, retiredAAD(v.vaultID, rr), rr.domains, rr.embed)
		}
	}
	return out
}

// UpdateScope changes a secret's metadata without touching its value. The record is
// re-sealed because its scope is part of the authenticated data.
func (v *Vault) UpdateScope(name string, s ScopeUpdate, actor Actor) (Meta, error) {
	if v.readOnly {
		return Meta{}, newErr(CodeReadOnly, "the vault is open read-only")
	}
	name, err := NormalizeName(name)
	if err != nil {
		return Meta{}, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.refreshLocked(); err != nil {
		return Meta{}, err
	}
	old := v.records[name]
	if old == nil {
		return Meta{}, newErr(CodeUnknown, "no secret with that name")
	}
	if !old.readable {
		return Meta{}, newErr(CodeCorrupt, "secret "+name+" cannot be decrypted; add its value again")
	}
	if old.stale {
		return Meta{}, newErr(CodeCorrupt, "secret "+name+" comes from a rolled-back vault file; add its value again")
	}
	pt, err := v.keys.open(old.nonce, old.ct, recordAAD(v.vaultID, &old.meta))
	if err != nil {
		return Meta{}, newErr(CodeCorrupt, "secret "+name+" cannot be decrypted; add its value again")
	}
	defer wipe(pt)
	m := old.meta
	m.domains, m.embed = slices.Clone(m.domains), slices.Clone(m.embed)
	m.sessions, m.agents = slices.Clone(m.sessions), slices.Clone(m.agents)
	if err := applyScope(&m, s); err != nil {
		return Meta{}, err
	}
	m.updated = v.now().UTC()
	// A new version on every change: an older copy of the record, with its older
	// scope, can then be told apart and refused.
	m.version = v.nextVersion(name, m.version)
	nr := &record{meta: m, readable: true, since: old.since}
	nr.nonce, nr.ct = v.keys.seal(pt, recordAAD(v.vaultID, &nr.meta))
	v.records[name] = nr
	if err := v.persistLocked(); err != nil {
		v.records[name] = old
		return Meta{}, err
	}
	v.auditLocked(AuditEntry{Event: AuditScope, Name: name, Kind: m.kind, Actor: actor, Result: "ok"})
	return v.metaLocked(nr), nil
}

// Delete removes a secret. Its value stays masked for RetiredTTL.
func (v *Vault) Delete(name string, actor Actor) error {
	if v.readOnly {
		return newErr(CodeReadOnly, "the vault is open read-only")
	}
	name, err := NormalizeName(name)
	if err != nil {
		return err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.refreshLocked(); err != nil {
		return err
	}
	old := v.records[name]
	if old == nil {
		return newErr(CodeUnknown, "no secret with that name")
	}
	prevRetired := v.retired
	if old.readable {
		if err := v.retireLocked(old, v.now().UTC()); err != nil {
			return err
		}
	}
	delete(v.records, name)
	if err := v.persistLocked(); err != nil {
		v.records[name] = old
		v.retired = prevRetired
		return err
	}
	v.usage.remove(name)
	v.auditLocked(AuditEntry{Event: AuditDelete, Name: name, Kind: old.kind, Actor: actor, Result: "ok"})
	return nil
}

// Meta is a secret's metadata. It never holds the value or its ciphertext.
type Meta struct {
	Name         string     `json:"name"`
	Kind         Kind       `json:"kind"`
	Domains      []string   `json:"domains"`
	EmbedOrigins []string   `json:"embed_origins"`
	Sessions     []string   `json:"sessions"`
	Agents       []string   `json:"agents"`
	Note         string     `json:"note"`
	Version      uint64     `json:"version"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	LastUsedAt   *time.Time `json:"last_used_at,omitempty"`
	UseCount     uint64     `json:"use_count"`
	// Readable is false when the record fails authentication (wrong key, damage, or
	// an edit of its metadata). Its metadata is then untrusted and it cannot be used.
	Readable  bool `json:"readable"`
	AnyDomain bool `json:"any_domain,omitempty"`
	// Stale is true when the record authenticates but is older than the version
	// this vault last wrote for the name (vault.json was rolled back to an older
	// copy). It is masked but cannot be used; adding the value again fixes it.
	Stale bool `json:"stale,omitempty"`
}

func (v *Vault) metaLocked(r *record) Meta {
	var m Meta
	if r.readable {
		m = Meta{
			Name: r.name, Kind: r.kind,
			Domains: nonNil(patternStrings(r.domains)), EmbedOrigins: nonNil(patternStrings(r.embed)),
			Sessions: nonNil(slices.Clone(r.sessions)), Agents: nonNil(slices.Clone(r.agents)),
			Note: r.note, Version: r.version, CreatedAt: r.created, UpdatedAt: r.updated, Readable: !r.stale,
			AnyDomain: len(r.domains) == 1 && r.domains[0].IsAny(), Stale: r.stale,
		}
	} else {
		raw := r.raw
		m = Meta{
			Name: raw.Name, Kind: raw.Kind,
			Domains: nonNil(slices.Clone(raw.Domains)), EmbedOrigins: nonNil(slices.Clone(raw.EmbedOrigins)),
			Sessions: nonNil(slices.Clone(raw.Sessions)), Agents: nonNil(slices.Clone(raw.Agents)),
			Note: raw.Note, Version: raw.Version, CreatedAt: raw.CreatedAt, UpdatedAt: raw.UpdatedAt,
		}
	}
	if u, ok := v.usage.get(r.name); ok {
		t := u.LastUsedAt
		m.LastUsedAt, m.UseCount = &t, u.UseCount
	}
	return m
}

// Describe returns one secret's metadata.
func (v *Vault) Describe(name string) (Meta, error) {
	name, err := NormalizeName(name)
	if err != nil {
		return Meta{}, err
	}
	v.maybeRefresh()
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.closed {
		return Meta{}, errClosed
	}
	r := v.records[name]
	if r == nil {
		return Meta{}, newErr(CodeUnknown, "no secret with that name")
	}
	return v.metaLocked(r), nil
}

// List returns metadata of secrets sorted by name, from offset, at most limit
// (limit <= 0 means all), and the total count.
func (v *Vault) List(offset, limit int) ([]Meta, int) {
	v.maybeRefresh()
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.closed {
		return nil, 0
	}
	names := v.sortedNames()
	total := len(names)
	if offset < 0 {
		offset = 0
	}
	if offset > total {
		offset = total
	}
	names = names[offset:]
	if limit > 0 && limit < len(names) {
		names = names[:limit]
	}
	out := make([]Meta, 0, len(names))
	for _, n := range names {
		out = append(out, v.metaLocked(v.records[n]))
	}
	return out, total
}

// Status summarizes the vault for status routes and doctor checks.
type Status struct {
	VaultID    string   `json:"vault_id"`
	KeyID      string   `json:"key_id"`
	KeySource  string   `json:"key_source"`
	Count      int      `json:"count"`
	Unreadable []string `json:"unreadable"`
	ReadOnly   bool     `json:"read_only"`
	Scratch    bool     `json:"scratch"`
}

// Status returns the vault status.
func (v *Vault) Status() Status {
	v.maybeRefresh()
	v.mu.RLock()
	defer v.mu.RUnlock()
	s := Status{ReadOnly: v.readOnly, Scratch: v.scratch, Unreadable: []string{}}
	if v.closed {
		return s
	}
	s.VaultID, s.KeyID, s.KeySource, s.Count = v.vaultID, v.keys.keyID, v.keySource, len(v.records)
	for _, n := range v.sortedNames() {
		if r := v.records[n]; !r.readable || r.stale {
			s.Unreadable = append(s.Unreadable, n)
		}
	}
	for i := range v.junk {
		s.Unreadable = append(s.Unreadable, fmt.Sprintf("#invalid-%d", i+1))
	}
	return s
}

// Use describes where and by whom a secret is about to be used.
type Use struct {
	Session string
	Profile string
	Agent   string // API token label; never a self-asserted client name
	Tab     string
	// Origins is the frame chain of the target: the origin of the frame that owns the
	// target element first, then each ancestor frame up to the top-level frame.
	Origins []string
	Action  Action
	Actor   Actor // defaults to ActorAgent
}

// Resolve releases a secret's value for one use after checking its scope against u,
// and writes one audit row either way. The caller must Wipe the result as soon as
// the value has been used. Refusals wrap ErrRefused and carry a specific code.
func (v *Vault) Resolve(name string, u Use) (*Plain, error) {
	if v.readOnly {
		return nil, newErr(CodeReadOnly, "secrets are used only by the process that owns the vault")
	}
	v.maybeRefresh()
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.closed {
		return nil, errClosed
	}
	r, err := v.authorizeLocked(name, u, "")
	if err != nil {
		v.auditUseLocked(name, r, u, err)
		return nil, err
	}
	p, err := v.openLocked(r)
	if err != nil {
		v.auditUseLocked(name, r, u, err)
		return nil, err
	}
	if err := v.auditUseLocked(name, r, u, nil); err != nil {
		p.Wipe()
		return nil, err
	}
	v.usage.record(r.name, v.now().UTC())
	return p, nil
}

// authorizeLocked checks every rule for releasing r to u, without decrypting. field
// is "username" or "password" when a part of a basic_auth secret is asked for (a
// placeholder with a field), else "". An unknown name is never echoed: it may be a
// value pasted where a name belongs.
func (v *Vault) authorizeLocked(name string, u Use, field string) (*record, error) {
	n, err := NormalizeName(name)
	if err != nil {
		return nil, refuse(CodeUnknown, "no secret with that name")
	}
	r := v.records[n]
	if r == nil {
		return nil, refuse(CodeUnknown, "no secret with that name")
	}
	if !r.readable {
		return r, refuse(CodeCorrupt, "secret "+n+" cannot be decrypted; the user must add it again")
	}
	if r.stale {
		return r, refuse(CodeCorrupt, "secret "+n+" comes from a rolled-back vault file; the user must add it again")
	}
	if v.auditKey == nil {
		return r, refuse(CodeCorrupt, "the vault's audit log is unusable, so secrets cannot be used")
	}
	if err := checkKindAction(r, u.Action, field); err != nil {
		return r, err
	}
	if err := checkOrigins(r, u.Origins); err != nil {
		return r, err
	}
	if len(r.sessions) > 0 && !matchSession(r.sessions, u.Session, u.Profile) {
		return r, refuse(CodeSessionDenied, n+" is not allowed in this session")
	}
	if len(r.agents) > 0 && !matchGlobs(r.agents, u.Agent) {
		return r, refuse(CodeAgentDenied, n+" is not allowed for this agent")
	}
	return r, nil
}

// checkKindAction enforces which kinds a use may release as they are stored. A note
// is never released. A TOTP seed (the otpauth URL) is released only to generate a
// code (ActionTOTP), and a basic_auth secret only whole for HTTP authentication
// (ActionBasicAuth) or as one field for a placeholder; neither is typed as-is.
// ActionTOTP and ActionBasicAuth in turn apply only to their kinds.
func checkKindAction(r *record, a Action, field string) error {
	switch {
	case r.kind == KindNote:
		return refuse(CodeKindMismatch, r.name+" is a note and is never typed")
	case r.kind == KindTOTPSeed && a != ActionTOTP:
		return refuse(CodeKindMismatch, r.name+" is a TOTP seed; it is only used to generate codes")
	case r.kind == KindBasicAuth && a != ActionBasicAuth && field == "":
		return refuse(CodeKindMismatch, r.name+" is a basic_auth secret; use its .username or .password")
	case a == ActionTOTP && r.kind != KindTOTPSeed:
		return refuse(CodeKindMismatch, "a TOTP code needs a totp_seed secret; "+r.name+" is "+string(r.kind))
	case a == ActionBasicAuth && r.kind != KindBasicAuth:
		return refuse(CodeKindMismatch, "HTTP authentication needs a basic_auth secret; "+r.name+" is "+string(r.kind))
	}
	return nil
}

// checkOrigins applies the frame rules: the target frame must match the secret's
// domains; every ancestor must match its domains or embed origins.
func checkOrigins(r *record, origins []string) error {
	if len(origins) == 0 {
		return refuse(CodeDomainDenied, "the target frame's origin is unknown")
	}
	target, err := ParseOrigin(origins[0])
	if err != nil {
		return refuse(CodeDomainDenied, r.name+" cannot be used in a frame with an opaque or unsupported origin")
	}
	switch matchPatterns(r.domains, target) {
	case Insecure:
		return refuse(CodeInsecureOrigin, r.name+" is not allowed over plain http on "+target.String())
	case NoMatch:
		return refuse(CodeDomainDenied, fmt.Sprintf("%s is allowed on %s; this field is on %s",
			r.name, strings.Join(patternStrings(r.domains), ", "), target.String()))
	}
	for _, s := range origins[1:] {
		o, err := ParseOrigin(s)
		if err != nil {
			return refuse(CodeFrameDenied, r.name+" cannot be used inside a frame with an opaque or unsupported origin")
		}
		res := matchPatterns(r.domains, o)
		if res != Matched {
			if er := matchPatterns(r.embed, o); er > res {
				res = er
			}
		}
		switch res {
		case Insecure:
			return refuse(CodeInsecureOrigin, r.name+" is not allowed inside a plain http page "+o.String())
		case NoMatch:
			return refuse(CodeFrameDenied, fmt.Sprintf("%s's login is embedded in %s, which is not allowed", r.name, o.String()))
		}
	}
	return nil
}

func matchSession(pats []string, session, profile string) bool {
	for _, p := range pats {
		if rest, ok := strings.CutPrefix(p, "profile:"); ok {
			if profile != "" {
				if m, _ := path.Match(rest, profile); m {
					return true
				}
			}
			continue
		}
		if session != "" {
			if m, _ := path.Match(p, session); m {
				return true
			}
		}
	}
	return false
}

func matchGlobs(pats []string, s string) bool {
	if s == "" {
		return false
	}
	for _, p := range pats {
		if m, _ := path.Match(p, s); m {
			return true
		}
	}
	return false
}

// openLocked decrypts r into a Plain.
func (v *Vault) openLocked(r *record) (*Plain, error) {
	pt, err := v.keys.open(r.nonce, r.ct, recordAAD(v.vaultID, &r.meta))
	if err != nil {
		return nil, refuse(CodeCorrupt, "secret "+r.name+" cannot be decrypted")
	}
	return &Plain{name: r.name, kind: r.kind, b: pt}, nil
}

func (v *Vault) auditUseLocked(name string, r *record, u Use, refusal error) error {
	e := AuditEntry{
		Event: AuditUse, Name: name, Session: u.Session, Tab: u.Tab, Agent: u.Agent,
		Actor: u.Actor, Action: u.Action, Result: "ok",
	}
	// Only a stored secret's own name is logged: an unknown or malformed name may be
	// a value pasted where a name belongs, normalized past what the masker knows.
	e.Name = ""
	if r != nil {
		e.Name, e.Kind = r.name, r.kind
	} else if refusal != nil {
		e.Detail = "unknown secret name"
	}
	if e.Actor == "" {
		e.Actor = ActorAgent
	}
	if len(u.Origins) > 0 {
		e.FrameOrigin = originForAudit(u.Origins[0])
		e.Origin = e.FrameOrigin
		e.TopOrigin = originForAudit(u.Origins[len(u.Origins)-1])
	}
	if refusal != nil {
		e.Event = AuditRefuse
		e.Result = string(action.CodeOf(refusal))
	}
	return v.auditLocked(e)
}

// originForAudit reduces whatever the caller passed to a serialized origin, so a
// full URL (with a query that may hold anything) never reaches the audit log.
func originForAudit(s string) string {
	o, err := ParseOrigin(s)
	if err != nil {
		return "null"
	}
	return o.String()
}

// applyScope validates and applies a ScopeUpdate to m.
func applyScope(m *meta, s ScopeUpdate) error {
	switch {
	case s.AnyDomain:
		if s.Domains != nil && !(len(*s.Domains) == 0 || (len(*s.Domains) == 1 && strings.TrimSpace((*s.Domains)[0]) == AnyDomain)) {
			return scopeErr("any-domain cannot be combined with a domain list")
		}
		m.domains = []Pattern{{mode: modeAny}}
	case s.Domains != nil:
		if len(*s.Domains) > maxScopeItems {
			return scopeErr("too many domain patterns")
		}
		ps, err := ParsePatterns(*s.Domains)
		if err != nil {
			return err
		}
		if len(ps) == 1 && ps[0].IsAny() {
			return scopeErr(`"*" needs the explicit any-domain option`)
		}
		m.domains = ps
	}
	if s.EmbedOrigins != nil {
		if len(*s.EmbedOrigins) > maxScopeItems {
			return scopeErr("too many embed origins")
		}
		ps, err := ParsePatterns(*s.EmbedOrigins)
		if err != nil {
			return err
		}
		for _, p := range ps {
			if p.IsAny() {
				return scopeErr(`embed origins cannot be "*"`)
			}
		}
		m.embed = ps
	}
	if s.Sessions != nil {
		xs, err := validateGlobs(*s.Sessions, "session")
		if err != nil {
			return err
		}
		m.sessions = xs
	}
	if s.Agents != nil {
		xs, err := validateGlobs(*s.Agents, "agent")
		if err != nil {
			return err
		}
		m.agents = xs
	}
	if s.Note != nil {
		if len(*s.Note) > maxNoteLen || !utf8.ValidString(*s.Note) {
			return scopeErr("the note is too long or not valid text")
		}
		m.note = *s.Note
	}
	if m.kind.NeedsDomains() && len(m.domains) == 0 {
		return scopeErr("a " + string(m.kind) + " secret needs allowed domains (or the explicit any-domain option)")
	}
	return nil
}

// validateGlobs checks session/agent entries: names or path.Match globs, optionally
// "profile:GLOB" for sessions. Returns them de-duplicated and sorted.
func validateGlobs(list []string, what string) ([]string, error) {
	if len(list) > maxScopeItems {
		return nil, scopeErr("too many " + what + " entries")
	}
	out := make([]string, 0, len(list))
	for _, s := range list {
		s = strings.TrimSpace(s)
		if s == "" || len(s) > 128 {
			return nil, scopeErr("empty or too long " + what + " entry")
		}
		if !utf8.ValidString(s) {
			// JSON would turn the bad bytes into U+FFFD, so the list sealed and the
			// list read back after a restart would differ.
			return nil, scopeErr("a " + what + " entry is not valid UTF-8")
		}
		for _, c := range s {
			if c < 0x21 || c == 0x7f || c == ',' {
				return nil, scopeErr("invalid character in a " + what + " entry")
			}
		}
		glob := s
		if what == "session" {
			glob = strings.TrimPrefix(s, "profile:")
		}
		if _, err := path.Match(glob, ""); err != nil {
			return nil, scopeErr("invalid " + what + " pattern")
		}
		out = append(out, s)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func validateValue(b []byte) error {
	switch {
	case len(b) == 0:
		return newErr(CodeValueInvalid, "the value is empty")
	case len(b) > maxValueSize:
		return newErr(CodeValueInvalid, "the value is longer than 64 KiB")
	case !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0:
		return newErr(CodeValueInvalid, "the value is not valid text")
	}
	return nil
}

func validateForKind(k Kind, b []byte) error {
	switch k {
	case KindBasicAuth:
		u, p, err := splitBasicAuth(b)
		if err != nil {
			return err
		}
		wipe(u)
		wipe(p)
	case KindTOTPSeed:
		if !bytes.HasPrefix(b, []byte("otpauth://totp/")) {
			return newErr(CodeValueInvalid, "a totp_seed secret is an otpauth://totp/ URL")
		}
	}
	return nil
}

// basicAuthJSON is the plaintext layout of a basic_auth secret.
type basicAuthJSON struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// BasicAuthValue encodes a username and password as the value of a basic_auth secret.
func BasicAuthValue(username, password string) []byte {
	b, _ := json.Marshal(basicAuthJSON{Username: username, Password: password})
	return b
}

func splitBasicAuth(b []byte) (user, pass []byte, err error) {
	var v basicAuthJSON
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if dec.Decode(&v) != nil || v.Username == "" || v.Password == "" || strings.ContainsRune(v.Username, ':') {
		return nil, nil, newErr(CodeValueInvalid, `a basic_auth value holds a username (without ":") and a password`)
	}
	return []byte(v.Username), []byte(v.Password), nil
}

// pruneBackups removes rotation backups older than backupTTL.
func (v *Vault) pruneBackups() {
	dir := filepath.Join(v.dir, dirBackups)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := v.now().Add(-backupTTL)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() && info.ModTime().Before(cutoff) {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
