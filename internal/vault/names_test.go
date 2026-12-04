package vault

import (
	"context"
	"testing"
)

func TestNormalizeName(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"acme password", "ACME_PASSWORD", true},
		{"ACME_PASSWORD", "ACME_PASSWORD", true},
		{"acme-password", "ACME_PASSWORD", true},
		{"  acme.api/key  ", "ACME_API_KEY", true},
		{"acme__pw", "ACME_PW", true},
		{"_acme_", "ACME", true},
		{"a1", "A1", true},
		{"a", "", false},    // too short
		{"1abc", "", false}, // must start with a letter
		{"pässword", "", false},
		{"acme;drop", "", false},
		{"", "", false},
		{"A123456789012345678901234567890123456789012345678901234567890123", "A123456789012345678901234567890123456789012345678901234567890123", true},
		{"A1234567890123456789012345678901234567890123456789012345678901234", "", false}, // 65
	}
	for _, c := range cases {
		got, err := NormalizeName(c.in)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("NormalizeName(%q) = %q, %v; want %q ok=%v", c.in, got, err, c.want, c.ok)
		}
		if err != nil {
			wantCode(t, err, CodeNameInvalid)
		}
	}
}

func TestValidName(t *testing.T) {
	for s, want := range map[string]bool{"AB": true, "A_1": true, "a_1": false, "A": false, "_A": false, "A-B": false} {
		if ValidName(s) != want {
			t.Errorf("ValidName(%q) != %v", s, want)
		}
	}
}

// TestPlaceholderNames: malformed tags and names
// fail with SECRET_PLACEHOLDER_INVALID; <totp> on a non-TOTP secret fails with
// SECRET_KIND_MISMATCH; near-miss tags are still detected for the request scanner.
func TestPlaceholderNames(t *testing.T) {
	invalid := []string{
		"<secret>bad name</secret>",
		"<SECRET >X</secret>",
		"<secret>X</SECRET>",
		"<secret>1ABC</secret>",
		"<secret>A</secret>",
		"<secret>APP.email</secret>",
		"<secret>ıD</secret>", // non-ASCII letter that upper-cases to ASCII
		"pre <secret>APP_PASSWORD",
		"</secret> stray",
		"<totp>APP.username</totp>",
		"<secret><secret>X</secret></secret>",
	}
	for _, s := range invalid {
		if _, err := ParsePlaceholders(s); err == nil {
			t.Errorf("ParsePlaceholders(%q): want SECRET_PLACEHOLDER_INVALID, got nil", s)
		} else {
			wantCode(t, err, CodePlaceholderInvalid)
		}
		if !HasPlaceholder(s) {
			t.Errorf("HasPlaceholder(%q) = false", s)
		}
	}

	parts, err := ParsePlaceholders("user <secret>app_password</secret> and <secret>APP_BASIC.username</secret><totp>App_Totp</totp>!")
	if err != nil {
		t.Fatal(err)
	}
	want := []Part{
		{Kind: PartLiteral, Text: "user "},
		{Kind: PartSecret, Name: "APP_PASSWORD"},
		{Kind: PartLiteral, Text: " and "},
		{Kind: PartSecret, Name: "APP_BASIC", Field: "username"},
		{Kind: PartTOTP, Name: "APP_TOTP"},
		{Kind: PartLiteral, Text: "!"},
	}
	if len(parts) != len(want) {
		t.Fatalf("got %d parts, want %d", len(parts), len(want))
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Errorf("part %d = %+v, want %+v", i, parts[i], want[i])
		}
	}
	if HasPlaceholder("a < b > c secret") {
		t.Error("HasPlaceholder on plain text")
	}

	// Kind mismatches are decided at resolution time.
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	putCanaries(t, v)
	use := Use{Session: "s1", Origins: []string{"https://app.test"}, Action: ActionFill}
	for _, s := range []string{
		"<totp>APP_PASSWORD</totp>",
		"<secret>APP_TOTP</secret>",
		"<secret>APP_BASIC</secret>",
		"<secret>APP_PASSWORD.password</secret>",
	} {
		_, err := v.Expand(context.Background(), ExpandRequest{Use: use, Text: s})
		wantCode(t, err, CodeKindMismatch)
	}
}
