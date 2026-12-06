package vault

import (
	"context"
	"encoding/base32"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestTOTPRFC6238Vectors checks the generator against the test vectors of RFC 6238,
// appendix B (8 digits, 30-second steps, one seed per algorithm).
func TestTOTPRFC6238Vectors(t *testing.T) {
	t.Parallel()
	seeds := map[string]string{
		"SHA1":   "12345678901234567890",
		"SHA256": "12345678901234567890123456789012",
		"SHA512": "1234567890123456789012345678901234567890123456789012345678901234",
	}
	vectors := []struct {
		unix int64
		want map[string]string
	}{
		{59, map[string]string{"SHA1": "94287082", "SHA256": "46119246", "SHA512": "90693936"}},
		{1111111109, map[string]string{"SHA1": "07081804", "SHA256": "68084774", "SHA512": "25091201"}},
		{1111111111, map[string]string{"SHA1": "14050471", "SHA256": "67062674", "SHA512": "99943326"}},
		{1234567890, map[string]string{"SHA1": "89005924", "SHA256": "91819424", "SHA512": "93441116"}},
		{2000000000, map[string]string{"SHA1": "69279037", "SHA256": "90698825", "SHA512": "38618901"}},
		{20000000000, map[string]string{"SHA1": "65353130", "SHA256": "77737706", "SHA512": "47863826"}},
	}
	for alg, seed := range seeds {
		u := fmt.Sprintf("otpauth://totp/Test:u?secret=%s&algorithm=%s&digits=8&period=30",
			base32.StdEncoding.EncodeToString([]byte(seed)), alg)
		for _, v := range vectors {
			p := &Plain{name: "T", kind: KindTOTPSeed, b: []byte(u)}
			code, err := GenerateTOTP(p, time.Unix(v.unix, 0))
			if err != nil {
				t.Fatalf("%s at %d: %v", alg, v.unix, err)
			}
			if !code.Equal([]byte(v.want[alg])) {
				t.Errorf("%s at %d: wrong code", alg, v.unix)
			}
			if code.Name() != "T" || code.Kind() != KindTOTPSeed {
				t.Errorf("code plain = %s/%s", code.Name(), code.Kind())
			}
		}
	}
}

// TestTOTPDefaultsAndForms: SHA1, 6 digits and 30 s by default; the secret may be
// lower case, unpadded, padded (also percent-encoded) or spaced; bad URLs are refused
// without quoting the seed.
func TestTOTPDefaultsAndForms(t *testing.T) {
	t.Parallel()
	seed := base32.StdEncoding.EncodeToString([]byte("12345678901234567890")) // GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ
	at := time.Unix(1111111111, 0)
	want := "050471" // the 8-digit RFC value 14050471, truncated to 6 digits
	for _, s := range []string{seed, strings.ToLower(seed), seed[:4] + " " + seed[4:], seed[:4] + "%20" + seed[4:]} {
		p := &Plain{name: "T", kind: KindTOTPSeed, b: []byte("otpauth://totp/Iss:u?issuer=Iss&secret=" + s)}
		code, err := GenerateTOTP(p, at)
		if err != nil || !code.Equal([]byte(want)) {
			t.Errorf("secret form %q: %v", s, err)
		}
	}
	// Padded secrets (RFC 4648 padding, literal or percent-encoded).
	padded := base32.StdEncoding.EncodeToString([]byte("1234567890"))
	if !strings.Contains(padded, "=") {
		padded = base32.StdEncoding.EncodeToString([]byte("12345"))
	}
	for _, s := range []string{padded, strings.ReplaceAll(padded, "=", "%3D")} {
		p := &Plain{name: "T", kind: KindTOTPSeed, b: []byte("otpauth://totp/x?secret=" + s)}
		if _, err := GenerateTOTP(p, at); err != nil {
			t.Errorf("padded %q: %v", s, err)
		}
	}
	for _, u := range []string{
		"otpauth://hotp/x?secret=" + seed,
		"otpauth://totp/x",
		"otpauth://totp/x?secret=",
		"otpauth://totp/x?secret=not*base32",
		"otpauth://totp/x?secret=" + seed + "&algorithm=MD5",
		"otpauth://totp/x?secret=" + seed + "&digits=4",
		"otpauth://totp/x?secret=" + seed + "&period=0",
	} {
		p := &Plain{name: "T", kind: KindTOTPSeed, b: []byte(u)}
		_, err := GenerateTOTP(p, at)
		if err == nil {
			t.Errorf("%s: accepted", u)
		} else if strings.Contains(err.Error(), seed) {
			t.Errorf("%s: the error quotes the seed", u)
		}
	}
}

// TestTOTPPlaceholderEndToEnd: a stored totp_seed expands to the current code as a
// secret segment, the otpauth URL and the bare seed are masked, and the code is not a
// mask entry of its own (it changes every period) but is typed as a secret.
func TestTOTPPlaceholderEndToEnd(t *testing.T) {
	t.Parallel()
	at := time.Unix(1111111111, 0)
	e := newEnv(t)
	v := e.open(func(o *Options) { o.Now = func() time.Time { return at } })
	defer v.Close()
	seed := base32.StdEncoding.EncodeToString([]byte("12345678901234567890"))
	url := "otpauth://totp/App:u?secret=" + seed + "&issuer=App"
	mustPut(t, v, "RFC_TOTP", KindTOTPSeed, url, "app.test")
	use := Use{Session: "s", Origins: []string{"https://app.test"}, Action: ActionTOTP}
	segs, err := v.Expand(context.Background(), ExpandRequest{Use: use, Text: "<totp>RFC_TOTP</totp>"})
	if err != nil {
		t.Fatal(err)
	}
	defer WipeSegments(segs)
	if len(segs) != 1 || !segs[0].IsSecret() || !segs[0].TOTP || !segs[0].Secret.Equal([]byte("050471")) {
		t.Fatalf("segments = %+v", segs)
	}
	if got := fmt.Sprint(segs[0].Secret); strings.Contains(got, "050471") {
		t.Fatalf("the code prints: %s", got)
	}
	masked := v.Masker().MaskString("seed " + seed + " url " + url)
	if strings.Contains(masked, seed) {
		t.Fatalf("the seed is not masked: %s", masked)
	}
}

// The bare seed of a one-time-code secret is masked however the URL spells the parameter's
// name: the generator reads "Secret=" and "SECRET=" as it reads "secret=".
func TestTOTPSeedMaskedWhateverTheParameterCase(t *testing.T) {
	const seed = "JBSWY3DPEHPK3PXP"
	for _, u := range []string{
		"otpauth://totp/App:u?secret=" + seed + "&issuer=App",
		"otpauth://totp/App:u?Secret=" + seed + "&issuer=App",
		"otpauth://totp/App:u?issuer=App&SECRET=" + seed,
		"otpauth://totp/App:u?secret=AAAAAAAAAAAAAAAA&Secret=" + seed,
	} {
		if _, err := totpCode([]byte(u), time.Unix(59, 0)); err != nil {
			t.Fatalf("%s: %v", u, err)
		}
		tbl := NewMaskTable(maskEntries("APP_TOTP", KindTOTPSeed, []byte(u)))
		if got := tbl.MaskString("the seed is " + seed + "."); strings.Contains(got, seed) {
			t.Errorf("%s: the bare seed is not masked: %q", u, got)
		}
		if got := tbl.MaskString("url " + u); strings.Contains(got, seed) {
			t.Errorf("%s: the URL is not masked: %q", u, got)
		}
	}
}
