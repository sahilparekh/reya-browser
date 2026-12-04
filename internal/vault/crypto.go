package vault

import (
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"slices"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

// KeySize is the size of a vault master key in bytes.
const KeySize = 32

const (
	infoRecord  = "reya-vault/v1/record"
	infoKeyID   = "reya-vault/v1/key-id"
	infoFileMAC = "reya-vault/v1/file-mac"
	infoHeadMAC = "reya-vault/v1/head-mac"
	aadPrefix   = "reya-vault/1\x00"
)

// errOpen is returned when a sealed blob does not authenticate. It carries no detail.
var errOpen = errors.New("vault: record does not authenticate")

// keySet holds what is derived from one master key for one vault.
type keySet struct {
	aead  cipher.AEAD // XChaCha20-Poly1305 under the record subkey
	keyID string
}

// deriveKeys derives the record cipher and the key id from master and vaultID.
// Subkeys come from HKDF-SHA256 with the vault id as salt, so the same master key
// used for two vaults yields unrelated subkeys.
func deriveKeys(master []byte, vaultID string) (*keySet, error) {
	if len(master) != KeySize {
		return nil, errors.New("vault: master key has the wrong size")
	}
	recKey, err := hkdf.Key(sha256.New, master, []byte(vaultID), infoRecord, chacha20poly1305.KeySize)
	if err != nil {
		return nil, err
	}
	defer wipe(recKey)
	aead, err := chacha20poly1305.NewX(recKey)
	if err != nil {
		return nil, err
	}
	kid, err := keyIDOf(master, vaultID)
	if err != nil {
		return nil, err
	}
	return &keySet{aead: aead, keyID: kid}, nil
}

// keyIDOf computes the public fingerprint of a master key for a vault:
// "kid_" + hex(HMAC-SHA256(K_id, "key-id")[:8]). It lets a wrong key be named before
// any decryption is attempted, and reveals nothing usable about the key.
func keyIDOf(master []byte, vaultID string) (string, error) {
	idKey, err := hkdf.Key(sha256.New, master, []byte(vaultID), infoKeyID, 32)
	if err != nil {
		return "", err
	}
	defer wipe(idKey)
	m := hmac.New(sha256.New, idKey)
	m.Write([]byte("key-id"))
	return "kid_" + hex.EncodeToString(m.Sum(nil)[:8]), nil
}

// seal encrypts plaintext with a fresh random 24-byte nonce.
func (k *keySet) seal(plaintext, aad []byte) (nonce, ct []byte) {
	nonce = make([]byte, chacha20poly1305.NonceSizeX)
	rand.Read(nonce) // never returns an error; panics if the OS source fails
	return nonce, k.aead.Seal(nil, nonce, plaintext, aad)
}

// open decrypts and authenticates a sealed blob. The caller wipes the result.
func (k *keySet) open(nonce, ct, aad []byte) ([]byte, error) {
	if len(nonce) != chacha20poly1305.NonceSizeX || len(ct) < chacha20poly1305.Overhead {
		return nil, errOpen
	}
	pt, err := k.aead.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, errOpen
	}
	return pt, nil
}

// recordScope is the security-relevant metadata bound to a record's ciphertext.
// Its JSON encoding (fixed field order, sorted lists, never null) is the canonical
// form used as additional authenticated data: anyone who edits the file to widen a
// secret's domains, sessions or agents, change its kind, or move a ciphertext to
// another name makes that record fail to decrypt.
type recordScope struct {
	Agents       []string `json:"agents"`
	Domains      []string `json:"domains"`
	EmbedOrigins []string `json:"embed_origins"`
	Kind         Kind     `json:"kind"`
	Name         string   `json:"name"`
	Sessions     []string `json:"sessions"`
	Type         string   `json:"type"`
	Version      uint64   `json:"version"`
}

type retiredScope struct {
	Kind      Kind   `json:"kind"`
	Name      string `json:"name"`
	RetiredAt string `json:"retired_at"`
	Type      string `json:"type"`
	Version   uint64 `json:"version"`
}

type auditKeyScope struct {
	Type string `json:"type"`
}

func sortedCopy(xs []string) []string {
	out := make([]string, len(xs))
	copy(out, xs)
	slices.Sort(out)
	return out
}

func aadFor(vaultID string, v any) []byte {
	j, err := json.Marshal(v)
	if err != nil { // only plain strings and integers: cannot fail
		panic(err)
	}
	b := make([]byte, 0, len(aadPrefix)+len(vaultID)+1+len(j))
	b = append(b, aadPrefix...)
	b = append(b, vaultID...)
	b = append(b, 0)
	return append(b, j...)
}

func recordAAD(vaultID string, m *meta) []byte {
	return aadFor(vaultID, recordScope{
		Agents:       sortedCopy(m.agents),
		Domains:      sortedCopy(patternStrings(m.domains)),
		EmbedOrigins: sortedCopy(patternStrings(m.embed)),
		Kind:         m.kind,
		Name:         m.name,
		Sessions:     sortedCopy(m.sessions),
		Type:         "record",
		Version:      m.version,
	})
}

func retiredAAD(vaultID string, r *retiredRec) []byte {
	return aadFor(vaultID, retiredScope{
		Kind:      r.kind,
		Name:      r.name,
		RetiredAt: r.retiredAt.UTC().Format(time.RFC3339Nano),
		Type:      "retired",
		Version:   r.version,
	})
}

func auditKeyAAD(vaultID string) []byte {
	return aadFor(vaultID, auditKeyScope{Type: "audit_key"})
}

// macKey derives a MAC subkey from the audit key. The audit key is random, sealed in
// vault.json and unchanged by key rotation, so these MACs need no re-keying when the
// master key changes.
func macKey(auditKey []byte, vaultID, info string) []byte {
	k, err := hkdf.Key(sha256.New, auditKey, []byte(vaultID), info, 32)
	if err != nil { // only for absurd lengths
		panic(err)
	}
	return k
}

// macWriter feeds length-prefixed fields to an HMAC, so field boundaries are
// unambiguous whatever the fields contain.
type macWriter struct{ h hash.Hash }

func newMAC(key []byte, domain string) macWriter {
	w := macWriter{hmac.New(sha256.New, key)}
	w.str(domain)
	return w
}

func (w macWriter) str(s string) {
	w.u64(uint64(len(s)))
	io.WriteString(w.h, s)
}

func (w macWriter) u64(x uint64) {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], x)
	w.h.Write(b[:])
}

func (w macWriter) sum() string { return hex.EncodeToString(w.h.Sum(nil)) }

// fileMAC authenticates what the per-record AEAD cannot: the header, the write
// counter, and which records and retired values make up this version of the file
// (each by name, version and nonce, which identify its sealed content). A file
// assembled from records of different versions, or with records removed, fails it.
func fileMAC(auditKey []byte, f *vaultFile) string {
	k := macKey(auditKey, f.VaultID, infoFileMAC)
	defer wipe(k)
	w := newMAC(k, "reya-vault/1 file")
	for _, s := range []string{f.Format, f.VaultID, f.KeyID, f.Cipher, f.CreatedAt.UTC().Format(time.RFC3339Nano), f.AuditKey.Nonce, f.AuditKey.CT} {
		w.str(s)
	}
	w.u64(f.Counter)
	w.u64(uint64(len(f.Records)))
	for i := range f.Records {
		r := &f.Records[i]
		w.str(r.Name)
		w.u64(r.Version)
		w.str(r.Nonce)
	}
	w.u64(uint64(len(f.Retired)))
	for i := range f.Retired {
		r := &f.Retired[i]
		w.str(r.Name)
		w.str(string(r.Kind))
		w.u64(r.Version)
		w.str(r.RetiredAt.UTC().Format(time.RFC3339Nano))
		w.str(r.Nonce)
	}
	return w.sum()
}

// newKey returns 32 random bytes.
func newKey() []byte {
	k := make([]byte, KeySize)
	rand.Read(k)
	return k
}

// randomHex returns n random bytes, hex-encoded.
func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// wipe zeroes b. Best effort: the Go runtime may have copied the bytes elsewhere.
func wipe(b []byte) {
	clear(b)
}
