package runtime

import (
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/vault"
)

// startsWithStored asks the masker, through the same MaskClipped path every tool result,
// snapshot, title and saved page goes through, whether any stored value starts with prefix.
// The agent only ever writes prefix (into a page it opened, an eval result, a title) and reads
// the masked text back: if a start of a value before an ellipsis were labelled, the masked line
// would differ from the text the agent wrote exactly when a stored value begins with prefix, a
// membership oracle the agent drives with no access to any value.
func startsWithStored(s *Service, prefix string) bool {
	line := prefix + "…"
	return s.MaskClipped(line+"\n") != line+"\n"
}

// MaskClipped must not be a prefix oracle: an agent that never received a value, and is on no
// site any secret allows, must not be able to ask "does a stored value start with X?" by
// writing X before an ellipsis and reading the masked output. checkPlaintext and the site rules
// do not apply there, because the agent only ever writes its own guesses, never a real value.
func TestReviewMaskClippedIsAPrefixOracle(t *testing.T) {
	v := scratchVault(t)
	domains := []string{"api.app.test"}
	const key = "sk-live-9fQ2xLr7TzW4mN8pKd3VbY6cHs1J"
	if _, err := v.Put(vault.PutRequest{Name: "API_TOKEN", Kind: vault.KindAPIKey, Value: []byte(key),
		Scope: vault.ScopeUpdate{Domains: &domains}, Actor: vault.ActorCLI}); err != nil {
		t.Fatal(err)
	}
	s := &Service{masker: &vaultSource{v: v}}

	// A correct six-byte prefix is distinguishable from a wrong one. The oracle must not be
	// able to tell the two apart (both should come back unchanged, as ordinary text).
	right := startsWithStored(s, key[:6]) // "sk-liv"
	wrong := startsWithStored(s, "zzzzzz")
	if right && !wrong {
		t.Errorf("MaskClipped leaks whether a stored value starts with a guessed prefix: right=%v wrong=%v", right, wrong)
	}
}

// Driving such an oracle one byte at a time would recover a whole value from a known public
// prefix (a vendor key prefix such as "sk-live-", the fixed "otpauth://totp/" of every seed, or
// a user name a page shows), over an alphabet the agent enumerates. Here: the full API key must
// not come out of its first six characters and masked reads alone.
func TestReviewMaskTailRecoversWholeValue(t *testing.T) {
	v := scratchVault(t)
	domains := []string{"api.app.test"}
	const key = "sk-live-9fQ2xLr7TzW4mN8pKd3VbY6cHs1J"
	if _, err := v.Put(vault.PutRequest{Name: "API_TOKEN", Kind: vault.KindAPIKey, Value: []byte(key),
		Scope: vault.ScopeUpdate{Domains: &domains}, Actor: vault.ActorCLI}); err != nil {
		t.Fatal(err)
	}
	s := &Service{masker: &vaultSource{v: v}}
	known := key[:6]
	for round := 0; round < 400 && len(known) < len(key)+1; round++ {
		next := ""
		for c := byte(0x21); c < 0x7f; c++ {
			if startsWithStored(s, known+string(c)) {
				next = known + string(c)
				break
			}
		}
		if next == "" {
			break // the whole value has been found
		}
		known = next
	}
	if strings.HasPrefix(known, key) {
		t.Errorf("recovered the whole stored API key from its six-character prefix by reading masked output only")
	}
}
