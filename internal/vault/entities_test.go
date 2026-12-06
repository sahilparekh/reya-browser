package vault

import (
	"strings"
	"testing"
)

// A value written with numeric character references is masked whatever the spelling of the
// reference: leading zeros, decimal or hexadecimal, either case, with or without a semicolon.
func TestMaskNumericEntities(t *testing.T) {
	const val = "it's-K9v'Qx7Lm2Zp"
	tab := NewMaskTable([]MaskEntry{{Name: "KEY", Value: []byte(val)}})
	for _, q := range []string{"&#39;", "&#039;", "&#0039;", "&#x27;", "&#X27;", "&#x0027;", "&#x00027;", "&apos;", "&#39"} {
		in := "<b>" + strings.ReplaceAll(val, "'", q) + "</b> and &#169; more"
		out := tab.MaskString(in)
		if strings.Contains(out, "K9v") || strings.Contains(out, "Lm2Zp") {
			t.Errorf("spelling %q: value shown in %q", q, out)
		}
		if !strings.Contains(out, "<b>[secret:KEY]</b> and &#169; more") {
			t.Errorf("spelling %q: got %q", q, out)
		}
		b, hits := tab.Mask([]byte(in))
		if string(b) != out || len(hits) == 0 {
			t.Errorf("spelling %q: Mask gave %q with %d hits", q, b, len(hits))
		}
		if got := string(tab.MaskBytes([]byte(in))); got != out {
			t.Errorf("spelling %q: MaskBytes gave %q", q, got)
		}
	}
	// Every character as a reference, in mixed spellings.
	var sb strings.Builder
	for i, r := range val {
		if i%2 == 0 {
			sb.WriteString("&#x" + strings.ToUpper(strings.Repeat("0", i%3)+itoa(int(r), 16)) + ";")
		} else {
			sb.WriteString("&#" + strings.Repeat("0", i%4) + itoa(int(r), 10) + ";")
		}
	}
	if out := tab.MaskString("x " + sb.String() + " y"); out != "x [secret:KEY] y" {
		t.Errorf("all references: got %q", out)
	}
	// Text with references and no value is left as it is.
	if in := "a &#169; b &#x2014; c"; tab.MaskString(in) != in {
		t.Errorf("plain references changed: %q", tab.MaskString(in))
	}
}

func itoa(v, base int) string {
	const d = "0123456789abcdef"
	if v == 0 {
		return "0"
	}
	var out []byte
	for ; v > 0; v /= base {
		out = append([]byte{d[v%base]}, out...)
	}
	return string(out)
}

// An open value (a user name) is masked like any other and its hits say so; a form two secrets
// share is open only when both are.
func TestMaskOpenHits(t *testing.T) {
	tab := NewMaskTable([]MaskEntry{
		{Name: "USER", Value: []byte("alice.longname@example"), Open: true},
		{Name: "PASS", Value: []byte("Tr0ub4dor&3-horse-staple")},
		{Name: "BOTH_A", Value: []byte("shared-value-0001"), Open: true},
		{Name: "BOTH_B", Value: []byte("shared-value-0001")},
	})
	_, hits := tab.Mask([]byte("u=alice.longname@example p=Tr0ub4dor&3-horse-staple s=shared-value-0001"))
	if len(hits) != 3 {
		t.Fatalf("hits = %v", hits)
	}
	if !hits[0].Open || hits[0].Name != "USER" {
		t.Errorf("user hit = %+v", hits[0])
	}
	if hits[1].Open || hits[1].Name != "PASS" {
		t.Errorf("password hit = %+v", hits[1])
	}
	if hits[2].Open || hits[2].Name != "BOTH_B" {
		t.Errorf("shared hit = %+v", hits[2])
	}
}

func TestWeakValue(t *testing.T) {
	for v, weak := range map[string]bool{
		"73104429":                      true,
		"123456789012":                  false,
		"hunter2":                       true,
		"correcthorse":                  true,
		"Rev1ew-Host-Secret-Value-Qz7k": false,
		"aB3$kLm9!xQ2":                  false,
		"":                              false,
	} {
		if got := WeakValue([]byte(v)) != ""; got != weak {
			t.Errorf("WeakValue(%d chars) = %v, want %v", len(v), got, weak)
		}
	}
	if w := WeakWarning("PIN", WeakValue([]byte("73104429"))); strings.Contains(w, "7310") || !strings.Contains(w, "PIN") {
		t.Errorf("warning = %q", w)
	}
	if WeakOf(KindUsername, []byte("bob")) != "" || WeakOf(KindTOTPSeed, []byte("JBSWY3DP")) != "" {
		t.Error("a user name or a TOTP seed was judged")
	}
}
