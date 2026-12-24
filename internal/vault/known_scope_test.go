package vault

import (
	"testing"
	"time"
)

func TestUnguessable(t *testing.T) {
	for v, want := range map[string]bool{
		"k9Zr4TqLw8VbXn2Mc7Hd5Js3":             true,
		"3f2504e0-4f89-41d3-9a0c-0305e82c3301": true,
		"k9Zr4TqLw8VbXn2Mc7H":                  false, // 19
		"73109942":                             false,
		"739201648273649182736451":             false, // digits only
		"correcthorsebatterystaple":            false, // letters only
		"a1a1a1a1a1a1a1a1a1a1a1a1":             false,
		"Summer2026!!":                         false,
	} {
		if got := Unguessable(KindAPIKey, []byte(v)); got != want {
			t.Errorf("%q: %v", v, got)
		}
	}
	if Unguessable(KindUsername, []byte("k9Zr4TqLw8VbXn2Mc7Hd5Js3")) {
		t.Error("a user name counts")
	}
}

// A value that was replaced or deleted keeps its scope while it is masked. After a restart the
// scope is not known, and allows nothing.
func TestKnownScopesOfReplacedAndDeletedValues(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	clock := now
	v := e.open(func(o *Options) { o.Now = func() time.Time { return clock } })
	check := func(when string, want ...string) {
		t.Helper()
		ks := v.KnownScopes("app_key")
		if len(ks) != len(want) {
			t.Fatalf("%s: %d scopes, want %d", when, len(ks), len(want))
		}
		for i, k := range ks {
			got := ""
			if len(k.Domains) > 0 {
				got = k.Domains[0].String()
			}
			if got != want[i] || k.Unguessable != (want[i] != "") {
				t.Errorf("%s: scope %d = %q, unguessable %v; want %q", when, i, got, k.Unguessable, want[i])
			}
		}
	}
	mustPut(t, v, "APP_KEY", KindAPIKey, "k9Zr4TqLw8VbXn2Mc7Hd5Js3", "app.test")
	check("stored", "app.test")
	mustPut(t, v, "APP_KEY", "", "p3Xs8RnYw5KdBv7Qm2Gf9Lt4")
	check("replaced", "app.test", "app.test")
	if err := v.Delete("APP_KEY", ActorCLI); err != nil {
		t.Fatal(err)
	}
	check("deleted", "app.test", "app.test")
	v.Close()
	v = e.open(func(o *Options) { o.Now = func() time.Time { return clock } })
	defer v.Close()
	check("reopened", "", "")
	clock = now.Add(RetiredTTL + time.Minute)
	check("expired")
}
