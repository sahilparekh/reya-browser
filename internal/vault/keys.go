package vault

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

func keysEqual(a, b []byte) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare(a, b) == 1
}

type keyAnswer struct {
	src KeySource
	key []byte
}

func answerNames(as []keyAnswer) string {
	names := make([]string, len(as))
	for i, a := range as {
		names[i] = a.src.Name()
	}
	return strings.Join(names, "+")
}

func wipeAnswers(as []keyAnswer) {
	for _, a := range as {
		wipe(a.key)
	}
}

// askSources asks every source for the vault's key. Sources that hold none are
// skipped; a keyring that cannot be reached is logged and skipped; a key file that
// is refused (wrong mode, inside the data directory) fails the open, because the
// user configured it explicitly. Two sources with different keys fail with
// VAULT_KEY_CONFLICT: nothing is read or written, and the message names sources only.
func (v *Vault) askSources(vaultID string) ([]keyAnswer, error) {
	var out []keyAnswer
	for _, s := range v.sources {
		k, err := s.Load(KeyRequest{VaultID: vaultID, DataDir: v.dataDir})
		switch {
		case errors.Is(err, ErrNoKey):
			continue
		case err != nil:
			if _, ok := s.(WritableKeySource); ok {
				v.log.Warn("vault: key source not available", "source", s.Name())
				continue
			}
			wipeAnswers(out)
			return nil, err
		}
		out = append(out, keyAnswer{src: s, key: k})
	}
	for _, a := range out[min(1, len(out)):] {
		if !keysEqual(out[0].key, a.key) {
			names := out[0].src.Name() + " and " + a.src.Name()
			wipeAnswers(out)
			return nil, newErr(CodeKeyConflict, "key sources "+names+" hold different vault keys; nothing was read or written")
		}
	}
	return out, nil
}

// unlock finds the master key for an existing vault and finishes an interrupted key
// rotation if one is detected. It returns the key, the (possibly replaced) file, the
// names of the answering sources and whether the key came from the writable source alone.
func (v *Vault) unlock(f *vaultFile) (master []byte, _ *vaultFile, names string, fromStore bool, err error) {
	answers, err := v.askSources(f.VaultID)
	if err != nil {
		return nil, nil, "", false, err
	}
	var cur []byte
	curKID := ""
	if len(answers) > 0 {
		cur = answers[0].key
		names = answerNames(answers)
		fromStore = len(answers) == 1 && v.store != nil && answers[0].src == KeySource(v.store)
		wipeAnswers(answers[1:])
		if curKID, err = keyIDOf(cur, f.VaultID); err != nil {
			wipe(cur)
			return nil, nil, "", false, err
		}
	}
	keyringOnly := len(answers) == 0 || fromStore

	// Keyring rotation recovery (steps are listed on RotateKey).
	if v.store != nil {
		if next, err := v.store.LoadSlot(f.VaultID, SlotNext); err == nil {
			nextKID, _ := keyIDOf(next, f.VaultID)
			switch {
			case nextKID == f.KeyID && curKID != f.KeyID && keyringOnly:
				// Crash after the file was switched to the new key: finish step 4.
				if !v.readOnly {
					if err := v.store.Store(f.VaultID, SlotCurrent, next); err != nil {
						wipe(next)
						wipe(cur)
						return nil, nil, "", false, err
					}
					v.store.Delete(f.VaultID, SlotNext)
					v.log.Warn("vault: finished an interrupted key rotation")
				}
				wipe(cur)
				cur, curKID, names, fromStore = next, nextKID, v.store.Name(), true
				next = nil
			case curKID == f.KeyID && !v.readOnly:
				// Either rotation finished but :next was left, or it stopped before
				// the file switched: the current key is right, :next is stale.
				v.store.Delete(f.VaultID, SlotNext)
			}
			wipe(next)
		}
	}

	// Rotation with an env or file key: vault.json.new holds the re-sealed vault
	// until it replaces vault.json.
	newPath := filepath.Join(v.dir, fileNew)
	if nf, _, err := v.readVaultFile(newPath); err == nil {
		switch {
		case cur != nil && curKID == nf.KeyID && curKID != f.KeyID && nf.VaultID == f.VaultID:
			if !v.readOnly {
				if err := v.switchToNew(); err != nil {
					wipe(cur)
					return nil, nil, "", false, err
				}
				v.log.Warn("vault: finished an interrupted key rotation")
			}
			f = nf
		case curKID == f.KeyID && !v.readOnly:
			os.Remove(newPath)
		}
	} else if !errors.Is(err, fs.ErrNotExist) && !v.readOnly && curKID == f.KeyID {
		os.Remove(newPath) // unparsable leftover of an interrupted write
	}

	switch {
	case cur == nil:
		return nil, nil, "", false, newErr(CodeKeyUnavailable, "no key source holds the key for this vault")
	case curKID != f.KeyID:
		wipe(cur)
		return nil, nil, "", false, newErr(CodeKeyUnavailable,
			fmt.Sprintf("the key from %s does not match this vault (vault expects %s, key is %s)", names, f.KeyID, curKID))
	}
	return cur, f, names, fromStore, nil
}

// switchToNew backs up vault.json and renames vault.json.new over it.
func (v *Vault) switchToNew() error {
	cur := filepath.Join(v.dir, fileVault)
	if err := v.backup(cur); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(v.dir, fileNew), cur); err != nil {
		return wrapErr(err, CodePermissions, "cannot replace the vault file")
	}
	return syncDir(v.dir)
}

// backup copies the file at path into backups/ (0700 / 0600).
func (v *Vault) backup(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return wrapErr(err, CodePermissions, "cannot read the vault file for a backup")
	}
	dir := filepath.Join(v.dir, dirBackups)
	if err := ensurePrivateDir(dir, v.log); err != nil {
		return err
	}
	name := "vault-" + v.now().UTC().Format("20060102T150405.000000000Z") + ".json"
	if err := writeFileAtomic(filepath.Join(dir, name), data, true); err != nil {
		return wrapErr(err, CodePermissions, "cannot write the vault backup")
	}
	return nil
}

// RotateOptions configures RotateKey.
type RotateOptions struct {
	// NewKeyOut receives the new key, base64url-encoded and followed by a newline,
	// when the current key comes from the environment or a key file. The user must
	// put it there before the next start. Required in that case; ignored when the key
	// lives in the OS keyring.
	NewKeyOut io.Writer
}

// RotateKey replaces the vault's master key and re-seals every record under it.
// It is crash-safe; a restart after a crash at any step yields a readable vault:
//
//  1. a new key K2 is stored in the keyring as vault:<id>:next;
//  2. vault.json.new is written with everything re-sealed under K2;
//  3. vault.json is backed up and vault.json.new renamed over it;
//  4. the keyring's vault:<id> is set to K2 and :next deleted.
//
// Open completes step 4 when the file already uses the :next key, and discards a
// stale :next or vault.json.new otherwise. For env and file keys there is no
// keyring step: the key is written to NewKeyOut before step 3, and Open completes
// step 3 if it finds a vault.json.new matching the key it was given.
// It returns the new key id.
func (v *Vault) RotateKey(o RotateOptions) (string, error) {
	if v.readOnly {
		return "", newErr(CodeReadOnly, "the vault is open read-only")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.refreshLocked(); err != nil {
		return "", err
	}
	for _, r := range v.records {
		if !r.readable {
			return "", newErr(CodeCorrupt, "secret "+r.name+" cannot be decrypted; delete or re-add it before rotating the key")
		}
	}
	if len(v.junk) > 0 {
		return "", newErr(CodeCorrupt, "the vault holds invalid records; repair it before rotating the key")
	}
	if v.auditKey == nil {
		return "", newErr(CodeCorrupt, "the vault's audit key is unreadable; restore the vault from a backup")
	}
	keyring := v.keyFromStore
	if !keyring {
		if v.keySource == "memory" {
			return "", newErr(CodeKeyUnavailable, "a scratch vault's key cannot be rotated")
		}
		if o.NewKeyOut == nil {
			return "", newErr(CodeKeyUnavailable, "the key comes from "+v.keySource+"; rotate with --print-new-key and update it there")
		}
	}

	k2 := newKey()
	defer wipe(k2)
	keys2, err := deriveKeys(k2, v.vaultID)
	if err != nil {
		return "", err
	}
	step := func(n int) error {
		if v.fault != nil {
			return v.fault(n)
		}
		return nil
	}

	// 1
	if keyring {
		if err := v.store.Store(v.vaultID, SlotNext, k2); err != nil {
			return "", err
		}
	}
	if err := step(1); err != nil {
		return "", err
	}
	// 2
	f, resealed, retired, err := v.resealLocked(keys2)
	if err != nil {
		return "", err
	}
	v.sealFile(f)
	data, err := encodeVaultFile(f)
	if err != nil {
		return "", err
	}
	newPath := filepath.Join(v.dir, fileNew)
	if err := writeFileAtomic(newPath, data, true); err != nil {
		return "", wrapErr(err, CodePermissions, "cannot write the re-sealed vault")
	}
	if !keyring {
		// The user must have the new key before the file switches to it.
		enc := EncodeKey(k2)
		_, err := o.NewKeyOut.Write(enc)
		wipe(enc)
		if err == nil {
			_, err = io.WriteString(o.NewKeyOut, "\n")
		}
		if err != nil {
			os.Remove(newPath)
			return "", wrapErr(err, CodeKeyUnavailable, "cannot write the new key; the rotation was abandoned")
		}
	}
	if err := step(2); err != nil {
		return "", err
	}
	// 3
	if err := v.switchToNew(); err != nil {
		return "", err
	}
	if err := step(3); err != nil {
		return "", err
	}
	// 4
	if keyring {
		if err := v.store.Store(v.vaultID, SlotCurrent, k2); err != nil {
			return "", err
		}
		if err := step(4); err != nil {
			return "", err
		}
		v.store.Delete(v.vaultID, SlotNext)
	}

	oldKID := v.keys.keyID
	v.keys = keys2
	for name, r := range resealed {
		v.records[name] = r
	}
	// The retired values were re-sealed too: install those, or they would no longer
	// open under the new key (and stop being masked), and the next write would save
	// the old-key ciphertexts back.
	v.retired = retired
	v.stamp, _ = statFile(filepath.Join(v.dir, fileVault))
	v.counter = f.Counter
	v.raiseAnchorLocked()
	v.gen.Add(1)
	v.auditLocked(AuditEntry{Event: AuditRotateKey, Actor: ActorCLI, Result: "ok", Detail: oldKID + " -> " + keys2.keyID})
	return keys2.keyID, nil
}

// resealLocked builds a vault file with every record, retired value and the audit
// key sealed under keys2, and returns the re-sealed records and retired values for
// the caller to install once the file has switched. The in-memory state is not
// changed.
func (v *Vault) resealLocked(keys2 *keySet) (*vaultFile, map[string]*record, []*retiredRec, error) {
	f := &vaultFile{
		Format: formatV1, VaultID: v.vaultID, KeyID: keys2.keyID, Cipher: cipherName, CreatedAt: v.createdAt.UTC(),
	}
	nonce, ct := keys2.seal(v.auditKey, auditKeyAAD(v.vaultID))
	f.AuditKey = encodeBlob(nonce, ct)
	out := make(map[string]*record, len(v.records))
	for _, name := range v.sortedNames() {
		r := v.records[name]
		aad := recordAAD(v.vaultID, &r.meta)
		pt, err := v.keys.open(r.nonce, r.ct, aad)
		if err != nil {
			return nil, nil, nil, newErr(CodeCorrupt, "secret "+name+" cannot be decrypted")
		}
		nr := &record{meta: r.meta, readable: true, stale: r.stale, since: r.since}
		nr.nonce, nr.ct = keys2.seal(pt, aad)
		wipe(pt)
		out[name] = nr
		f.Records = append(f.Records, encodeRecord(nr))
	}
	cutoff := v.now().Add(-RetiredTTL)
	var retired []*retiredRec
	for _, rr := range v.retired {
		if !rr.retiredAt.After(cutoff) {
			continue
		}
		aad := retiredAAD(v.vaultID, rr)
		pt, err := v.keys.open(rr.nonce, rr.ct, aad)
		if err != nil {
			continue
		}
		nr := &retiredRec{name: rr.name, kind: rr.kind, version: rr.version, retiredAt: rr.retiredAt, since: rr.since,
			scoped: rr.scoped, domains: rr.domains, embed: rr.embed}
		nr.nonce, nr.ct = keys2.seal(pt, aad)
		wipe(pt)
		retired = append(retired, nr)
		b := encodeBlob(nr.nonce, nr.ct)
		f.Retired = append(f.Retired, fileRetired{
			Name: rr.name, Kind: rr.kind, Version: rr.version, RetiredAt: rr.retiredAt.UTC(), Nonce: b.Nonce, CT: b.CT,
		})
	}
	return f, out, retired, nil
}

// InitSource names where Init puts a new key.
type InitSource string

// Init sources.
const (
	InitKeyring InitSource = "keyring"
	InitEnv     InitSource = "env"
	InitFile    InitSource = "file"
)

// InitOptions configures Init.
type InitOptions struct {
	Source  InitSource
	KeyFile string         // for InitFile: where to write the key; must be outside DataDir
	Keyring KeyringBackend // for InitKeyring; nil means OSKeyring()
	DataDir string         // defaults to the parent of the vault directory
	Logger  *slog.Logger
	Now     func() time.Time
}

// InitResult describes a new vault.
type InitResult struct {
	VaultID string
	KeyID   string
	Source  InitSource
	// Key is set only for InitEnv: the encoded key to show the user once (never log
	// it). The caller wipes it after printing.
	Key *KeyMaterial
}

// Init creates a new vault in dir with a new key held by the chosen source. When the
// keyring is chosen but cannot be reached (for example Linux without a D-Bus
// session), it fails with VAULT_KEY_UNAVAILABLE and a hint for the env and file
// sources, and writes no key anywhere.
func Init(dir string, o InitOptions) (*InitResult, error) {
	if _, err := os.Lstat(filepath.Join(dir, fileVault)); err == nil {
		return nil, newErr(CodeExists, "a vault already exists in this directory")
	}
	dataDir := o.DataDir
	if dataDir == "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		dataDir = filepath.Dir(abs)
	}
	opts := Options{Create: true, DataDir: dataDir, Logger: o.Logger, Now: o.Now}
	res := &InitResult{Source: o.Source}
	var key []byte
	defer func() { wipe(key) }()
	switch o.Source {
	case InitKeyring:
		b := o.Keyring
		if b == nil {
			b = OSKeyring()
		}
		opts.Sources = []KeySource{NewKeyringSource(b)}
	case InitEnv:
		key = newKey()
		opts.Sources = []KeySource{NewStaticKeySource("env", key)}
		res.Key = &KeyMaterial{b: EncodeKey(key)}
	case InitFile:
		if o.KeyFile == "" {
			return nil, newErr(CodeKeyUnavailable, "no key file path given")
		}
		if isInside(o.KeyFile, dataDir) {
			return nil, newErr(CodeKeyUnavailable, "the key file must be outside the data directory")
		}
		key = newKey()
		if err := writeKeyFile(o.KeyFile, key); err != nil {
			return nil, err
		}
		opts.Sources = []KeySource{NewFileKeySource(o.KeyFile)}
	default:
		return nil, newErr(CodeKeyUnavailable, "unknown key source "+string(o.Source))
	}
	v, err := Open(dir, opts)
	if err != nil {
		if o.Source == InitFile {
			os.Remove(o.KeyFile)
		}
		if res.Key != nil {
			res.Key.Wipe()
		}
		return nil, err
	}
	st := v.Status()
	res.VaultID, res.KeyID = st.VaultID, st.KeyID
	return res, v.Close()
}

// writeKeyFile creates path (0600, must not exist) holding the encoded key.
func writeKeyFile(path string, key []byte) error {
	// Private from the moment it exists (on Windows, whatever its folder hands down).
	f, err := osperm.CreatePrivate(path)
	if err != nil {
		return wrapErr(err, CodeKeyUnavailable, "cannot create the key file (it must not exist yet)")
	}
	enc := EncodeKey(key)
	defer wipe(enc)
	_, err = f.Write(enc)
	if err == nil {
		_, err = f.WriteString("\n")
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
		return wrapErr(err, CodeKeyUnavailable, "cannot write the key file")
	}
	return nil
}
