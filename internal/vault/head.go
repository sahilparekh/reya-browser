package vault

import (
	"bytes"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// The rollback anchor.
//
// Every record is sealed with its scope and version as associated data, and the
// whole of vault.json carries a MAC over its header, a write counter and the list of
// records. That stops edits and mix-and-match, but not the replay of an older,
// genuine copy of the file (a wider scope the user narrowed, a value the user
// rotated away). head.json, next to vault.json, remembers the highest write counter,
// the highest version of every name (deleted names included), and the newest audit
// row's sequence number and MAC, under its own MAC. At open, a record whose version
// is below the highest seen for its name is "stale": it is never released (it stays
// masked), and a file whose counter went backwards is reported. VerifyAudit fails
// when the audit log ends before the anchored row (rows cut off the end, or the log
// deleted).
//
// What this does not detect: an attacker who can write the vault directory and
// restores older copies of vault.json and head.json together, or deletes head.json
// (it is then rebuilt from the current file, with a warning in the log). Detecting
// that needs state outside the directory; the key file and environment sources have
// nowhere to keep it, and a keyring copy would mean a keychain write on every change.
type anchor struct {
	mu       sync.Mutex
	path     string
	key      []byte // head MAC key; nil when the audit key is unreadable
	vaultID  string
	readOnly bool
	log      *slog.Logger

	counter  uint64
	versions map[string]uint64
	auditSeq uint64
	auditMAC string
}

const headFormat = "reya-vault-head/1"

// headFile is the JSON layout of head.json.
type headFile struct {
	Format   string            `json:"format"`
	VaultID  string            `json:"vault_id"`
	Counter  uint64            `json:"counter"`
	Versions map[string]uint64 `json:"versions"`
	AuditSeq uint64            `json:"audit_seq"`
	AuditMAC string            `json:"audit_mac"`
	MAC      string            `json:"mac"`
}

func (h *headFile) mac(key []byte) string {
	w := newMAC(key, "reya-vault/1 head")
	w.str(h.Format)
	w.str(h.VaultID)
	w.u64(h.Counter)
	names := make([]string, 0, len(h.Versions))
	for n := range h.Versions {
		names = append(names, n)
	}
	slices.Sort(names)
	w.u64(uint64(len(names)))
	for _, n := range names {
		w.str(n)
		w.u64(h.Versions[n])
	}
	w.u64(h.AuditSeq)
	w.str(h.AuditMAC)
	return w.sum()
}

// loadAnchor reads head.json. found is false when it is missing or does not
// authenticate (the anchor then starts empty and is rebuilt from the vault file).
func loadAnchor(dir, vaultID string, auditKey []byte, readOnly bool, log *slog.Logger) (a *anchor, found bool) {
	a = &anchor{path: filepath.Join(dir, fileHead), vaultID: vaultID, readOnly: readOnly, log: log, versions: map[string]uint64{}}
	if auditKey == nil {
		return a, false
	}
	a.key = macKey(auditKey, vaultID, infoHeadMAC)
	data, _, err := readPrivateFile(a.path, maxFileSize, log)
	if errors.Is(err, fs.ErrNotExist) {
		return a, false
	}
	if err != nil {
		log.Error("vault: cannot read head.json; rollback detection restarts from the current vault file", "code", string(action.CodeOf(err)))
		return a, false
	}
	var h headFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&h) != nil || h.Format != headFormat || h.VaultID != vaultID ||
		!hmac.Equal([]byte(h.mac(a.key)), []byte(h.MAC)) {
		log.Error("vault: head.json does not authenticate; rollback detection restarts from the current vault file")
		return a, false
	}
	a.counter, a.auditSeq, a.auditMAC = h.Counter, h.AuditSeq, h.AuditMAC
	for n, ver := range h.Versions {
		if ValidName(n) {
			a.versions[n] = ver
		}
	}
	return a, true
}

// highest returns the highest version seen for name (0 if never seen).
func (a *anchor) highest(name string) uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.versions[name]
}

// audit returns the anchored audit head.
func (a *anchor) audit() (uint64, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.auditSeq, a.auditMAC
}

// raise records a newly written vault file: its counter and the versions of its
// records. Versions only go up, and names stay after a delete.
func (a *anchor) raise(counter uint64, versions map[string]uint64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.counter = max(a.counter, counter)
	for n, ver := range versions {
		if ver > a.versions[n] {
			a.versions[n] = ver
		}
	}
	return a.saveLocked(true)
}

// setAudit records the newest audit row.
func (a *anchor) setAudit(seq uint64, mac string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.auditSeq, a.auditMAC = seq, mac
	// Not fsynced: like the audit rows themselves. The rename keeps it whole.
	if err := a.saveLocked(false); err != nil {
		a.log.Warn("vault: cannot update head.json", "code", string(action.CodeOf(err)))
	}
}

func (a *anchor) saveLocked(durable bool) error {
	if a.readOnly || a.key == nil {
		return nil
	}
	h := headFile{Format: headFormat, VaultID: a.vaultID, Counter: a.counter, Versions: a.versions,
		AuditSeq: a.auditSeq, AuditMAC: a.auditMAC}
	h.MAC = h.mac(a.key)
	b, err := json.MarshalIndent(&h, "", "  ")
	if err != nil {
		return err
	}
	if fi, err := os.Lstat(a.path); err == nil && !fi.Mode().IsRegular() {
		return newErr(CodePermissions, "head.json is not a regular file")
	}
	return writeFileAtomic(a.path, append(b, '\n'), durable)
}

func (a *anchor) close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	wipe(a.key)
	a.key = nil
}
