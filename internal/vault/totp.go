package vault

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"hash"
	"strconv"
	"strings"
	"time"
)

// GenerateTOTP is the built-in TOTPFunc: it turns a totp_seed secret (an
// otpauth://totp/ URL) into the code for now, by RFC 6238. The URL's secret is base32;
// algorithm (SHA1, SHA256 or SHA512; default SHA1), digits (6 to 8; default 6) and
// period (seconds; default 30) are optional. The decoded seed is wiped before it
// returns, and the code comes back as a Plain like any other secret value, so it is
// typed and masked the same way. Errors never quote the seed.
func GenerateTOTP(seed *Plain, now time.Time) (*Plain, error) {
	var code []byte
	err := seed.WithValue(func(u []byte) error {
		var err error
		code, err = totpCode(u, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &Plain{name: seed.Name(), kind: KindTOTPSeed, b: code}, nil
}

// totpCode computes the code for an otpauth://totp/ URL at t.
func totpCode(u []byte, t time.Time) ([]byte, error) {
	if !bytes.HasPrefix(u, []byte("otpauth://totp/")) {
		return nil, errors.New("not an otpauth://totp/ URL")
	}
	q := bytes.IndexByte(u, '?')
	if q < 0 {
		return nil, errors.New("the URL has no secret parameter")
	}
	var secret []byte
	newHash, digits, period := sha1.New, 6, int64(30)
	for _, kv := range bytes.Split(u[q+1:], []byte("&")) {
		k, v, _ := bytes.Cut(kv, []byte("="))
		switch strings.ToLower(string(k)) {
		case "secret":
			secret = v
		case "algorithm":
			switch strings.ToUpper(string(v)) {
			case "SHA1":
				newHash = sha1.New
			case "SHA256":
				newHash = sha256.New
			case "SHA512":
				newHash = sha512.New
			default:
				return nil, errors.New("algorithm must be SHA1, SHA256 or SHA512")
			}
		case "digits":
			n, err := strconv.Atoi(string(v))
			if err != nil || n < 6 || n > 8 {
				return nil, errors.New("digits must be 6, 7 or 8")
			}
			digits = n
		case "period":
			n, err := strconv.ParseInt(string(v), 10, 64)
			if err != nil || n < 1 || n > 3600 {
				return nil, errors.New("period must be 1 to 3600 seconds")
			}
			period = n
		}
	}
	key, err := decodeTOTPSecret(secret)
	if err != nil {
		return nil, err
	}
	defer wipe(key)
	ts := t.Unix()
	if ts < 0 {
		return nil, errors.New("the time is before 1970")
	}
	return hotp(newHash, key, uint64(ts/period), digits), nil
}

// decodeTOTPSecret decodes a base32 secret as authenticator apps accept it: any case,
// with or without padding, spaces or hyphens (also percent-encoded). The copy it makes
// on the way is wiped.
func decodeTOTPSecret(s []byte) ([]byte, error) {
	clean := make([]byte, 0, len(s))
	defer func() { wipe(clean[:cap(clean)]) }()
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '%' && i+2 < len(s) && (string(s[i+1:i+3]) == "20" || strings.EqualFold(string(s[i+1:i+3]), "3D") || strings.EqualFold(string(s[i+1:i+3]), "2D")):
			i += 2
		case c == '=' || c == ' ' || c == '-' || c == '+':
		case c >= 'a' && c <= 'z':
			clean = append(clean, c-'a'+'A')
		default:
			clean = append(clean, c)
		}
	}
	if len(clean) == 0 {
		return nil, errors.New("the URL has no secret parameter")
	}
	enc := base32.StdEncoding.WithPadding(base32.NoPadding)
	key := make([]byte, enc.DecodedLen(len(clean)))
	n, err := enc.Decode(key, clean)
	if err != nil || n == 0 {
		wipe(key)
		return nil, errors.New("the secret is not base32")
	}
	return key[:n], nil
}

// hotp is RFC 4226's HOTP with dynamic truncation, zero-padded to digits.
func hotp(newHash func() hash.Hash, key []byte, counter uint64, digits int) []byte {
	m := hmac.New(newHash, key)
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	m.Write(msg[:])
	sum := m.Sum(nil)
	defer wipe(sum)
	off := sum[len(sum)-1] & 0x0f
	bin := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	mod := uint32(1)
	for range digits {
		mod *= 10
	}
	out := make([]byte, digits)
	v := bin % mod
	for i := digits - 1; i >= 0; i-- {
		out[i] = byte('0' + v%10)
		v /= 10
	}
	return out
}
