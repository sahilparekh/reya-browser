package cookiestore

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"sync"
)

// Key is one way to obtain the password that a browser's cookie encryption
// key is derived from. Keys are tried in order for each version prefix, and
// a Key's Password is called at most once per Reader, and only when a row
// with its prefix needs it (so a key that would raise an OS prompt is not
// touched when an earlier key works).
type Key struct {
	// Name identifies the source in results ("mock-keychain", "keychain",
	// "basic", "keyring", "empty", or a caller's own name).
	Name string
	// Prefix is the version prefix of the values it decrypts: "v10" or "v11".
	Prefix string
	// Iterations is the PBKDF2 iteration count: 1003 on macOS, 1 on Linux.
	Iterations int
	// Salt is the PBKDF2 salt; empty means "saltysalt".
	Salt []byte
	// Password returns the password. It may block on an OS prompt; it gets
	// the context of the read.
	Password func(ctx context.Context) ([]byte, error)
}

// StaticKey returns a Key with a fixed password and the default salt (for
// tests and for passwords obtained by the caller).
func StaticKey(name, prefix string, iterations int, password []byte) Key {
	pw := bytes.Clone(password)
	return Key{Name: name, Prefix: prefix, Iterations: iterations,
		Password: func(context.Context) ([]byte, error) { return bytes.Clone(pw), nil }}
}

// memoPassword calls get at most once and shares its answer, so two keys
// that read the same OS item (with different salts) ask the OS once.
func memoPassword(get func(context.Context) ([]byte, error)) func(context.Context) ([]byte, error) {
	var (
		once sync.Once
		pw   []byte
		err  error
	)
	return func(ctx context.Context) ([]byte, error) {
		once.Do(func() { pw, err = get(ctx) })
		return bytes.Clone(pw), err
	}
}

// Chromium's constants for cookie encryption on macOS and Linux.
const (
	// MockKeychainPassword is the password Chromium's mock keychain returns
	// (--use-mock-keychain on macOS).
	MockKeychainPassword = "mock_password"
	// BasicPassword is the fixed password of the Linux basic store
	// (--password-store=basic, or no keyring), used for "v10" values.
	BasicPassword = "peanuts"

	macIterations   = 1003
	linuxIterations = 1
)

// Salts. On macOS a browser whose user data directory is not the default
// one encrypts with prefix "v11" and the salt "pepper" (the default
// directory keeps "v10" and "saltysalt"); the password is the same.
var (
	defaultSalt = []byte("saltysalt")
	// MacCustomDirSalt is the salt of "v11" values on macOS.
	MacCustomDirSalt = []byte("pepper")
)

// Brand names a browser's keychain/keyring entries.
type Brand struct {
	// Service and Account name the macOS Keychain generic password.
	Service, Account string
	// Application is the "application" attribute of the Linux Secret
	// Service item.
	Application string
}

// Brands of the browsers we know.
var (
	BrandChrome   = Brand{Service: "Chrome Safe Storage", Account: "Chrome", Application: "chrome"}
	BrandChromium = Brand{Service: "Chromium Safe Storage", Account: "Chromium", Application: "chromium"}
)

// KeychainMode says which OS store a profile's browser used.
type KeychainMode string

const (
	// KeychainMock: the browser ran with --use-mock-keychain (macOS) or
	// --password-store=basic (Linux). No OS store is touched first.
	KeychainMock KeychainMode = "mock"
	// KeychainReal: the browser used the OS store (Keychain, Secret Service).
	KeychainReal KeychainMode = "real"
)

// DefaultKeys returns the keys to try for a profile written by a browser on
// goos ("darwin" or "linux"), most likely first. On macOS: prefix "v10"
// (default user data directory) and "v11" (any other directory, salt
// "pepper"), from the mock keychain or the Keychain item. On Linux: "v10"
// from the basic store, "v11" from the Secret Service or, when it had no
// item, the empty password. With KeychainMock the OS
// store is still listed last, so a profile that once ran with the real
// store is readable, but it is only asked if the fixed keys fail. Keys that
// need the OS store only work on that OS (they fail with ErrNoOSStore
// elsewhere).
func DefaultKeys(goos string, mode KeychainMode, b Brand) []Key {
	switch goos {
	case "darwin":
		mockV11 := StaticKey("mock-keychain", "v11", macIterations, []byte(MockKeychainPassword))
		mockV11.Salt = MacCustomDirSalt
		mock := []Key{StaticKey("mock-keychain", "v10", macIterations, []byte(MockKeychainPassword)), mockV11}
		pw := memoPassword(func(ctx context.Context) ([]byte, error) { return macKeychainPassword(ctx, b) })
		real := []Key{
			{Name: "keychain", Prefix: "v10", Iterations: macIterations, Password: pw},
			{Name: "keychain", Prefix: "v11", Iterations: macIterations, Salt: MacCustomDirSalt, Password: pw},
		}
		if mode == KeychainReal {
			return append(real, mock...)
		}
		return append(mock, real...)
	case "linux":
		basic := StaticKey("basic", "v10", linuxIterations, []byte(BasicPassword))
		ring := Key{Name: "keyring", Prefix: "v11", Iterations: linuxIterations,
			Password: func(ctx context.Context) ([]byte, error) { return linuxKeyringPassword(ctx, b) }}
		empty := StaticKey("empty", "v11", linuxIterations, nil)
		if mode == KeychainReal {
			return []Key{ring, empty, basic}
		}
		return []Key{basic, ring, empty}
	}
	return nil
}

// ErrNoOSStore means the key's OS store is not available on this system.
var ErrNoOSStore = errors.New("cookiestore: the operating system's password store is not available")

// decrypter decrypts encrypted_value blobs, trying keys lazily and
// remembering which key works per prefix.
type decrypter struct {
	keys []Key

	mu      sync.Mutex
	derived map[int][]byte // index in keys → AES key (nil: the password failed)
	tried   map[int]bool
	errs    map[string]error // key name → why its password was unavailable
	winner  map[string]int   // prefix → key index that last worked
}

func newDecrypter(keys []Key) *decrypter {
	return &decrypter{keys: keys, derived: map[int][]byte{}, tried: map[int]bool{},
		errs: map[string]error{}, winner: map[string]int{}}
}

func (d *decrypter) aesKey(ctx context.Context, i int) []byte {
	if d.tried[i] {
		return d.derived[i]
	}
	d.tried[i] = true
	k := d.keys[i]
	if k.Password == nil {
		return nil
	}
	pw, err := k.Password(ctx)
	if err != nil {
		d.errs[k.Name] = err
		return nil
	}
	it := k.Iterations
	if it <= 0 {
		it = 1
	}
	salt := k.Salt
	if len(salt) == 0 {
		salt = defaultSalt
	}
	key, err := pbkdf2.Key(sha1.New, string(pw), salt, it, 16)
	clear(pw)
	if err != nil {
		d.errs[k.Name] = err
		return nil
	}
	d.derived[i] = key
	return key
}

// decrypt returns the plaintext value of enc for a cookie of host, the name
// of the key that worked, and ok. hashPrefix says whether the plaintext
// starts with SHA-256(host) (database version 24 and later).
func (d *decrypter) decrypt(ctx context.Context, enc []byte, host string, hashPrefix bool) ([]byte, string, bool) {
	if len(enc) < 3 {
		return nil, "", false
	}
	prefix := string(enc[:3])
	ct := enc[3:]
	if len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return nil, "", false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	order := make([]int, 0, len(d.keys))
	if w, ok := d.winner[prefix]; ok {
		order = append(order, w)
	}
	for i, k := range d.keys {
		if k.Prefix == prefix && (len(order) == 0 || order[0] != i) {
			order = append(order, i)
		}
	}
	for _, i := range order {
		key := d.aesKey(ctx, i)
		if key == nil {
			continue
		}
		pt, ok := cbcDecrypt(key, ct)
		if !ok {
			continue
		}
		if hashPrefix {
			sum := sha256.Sum256([]byte(host))
			if len(pt) < len(sum) || !bytes.Equal(pt[:len(sum)], sum[:]) {
				clear(pt)
				continue
			}
			pt = pt[len(sum):]
		} else if !plausibleValue(pt) {
			clear(pt)
			continue
		}
		d.winner[prefix] = i
		return pt, d.keys[i].Name, true
	}
	return nil, "", false
}

// cbcDecrypt is AES-128-CBC with Chromium's fixed IV (16 spaces) and
// PKCS#7 padding. ok is false when the padding is wrong (the wrong key).
func cbcDecrypt(key, ct []byte) ([]byte, bool) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, false
	}
	iv := bytes.Repeat([]byte{' '}, aes.BlockSize)
	pt := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(pt, ct)
	n := int(pt[len(pt)-1])
	if n == 0 || n > aes.BlockSize || n > len(pt) {
		clear(pt)
		return nil, false
	}
	for _, c := range pt[len(pt)-n:] {
		if int(c) != n {
			clear(pt)
			return nil, false
		}
	}
	return pt[:len(pt)-n], true
}

// cbcEncrypt is the inverse of cbcDecrypt (used by tests and by callers
// that re-encrypt values).
func cbcEncrypt(key, pt []byte) []byte {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	n := aes.BlockSize - len(pt)%aes.BlockSize
	buf := append(bytes.Clone(pt), bytes.Repeat([]byte{byte(n)}, n)...)
	cipher.NewCBCEncrypter(block, bytes.Repeat([]byte{' '}, aes.BlockSize)).CryptBlocks(buf, buf)
	return buf
}

// plausibleValue reports whether b could be a cookie value: browsers never
// store control characters (other than tab) in one. A wrong key that
// happens to leave valid padding almost always produces some.
func plausibleValue(b []byte) bool {
	for _, c := range b {
		if c < 0x20 && c != '\t' || c == 0x7f {
			return false
		}
	}
	return true
}
