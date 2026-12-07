package vault

import (
	"slices"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/epoch"
)

// Put tells whoever keeps what was captured without a value before the value is where the
// mask can find it, and again once it is, for every value alike; nothing else it does tells.
func TestPutTellsBeforeAndAfterAValueIsStored(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	const first, second = "First-Late-Value-Qz7k", "Second-Late-Value-Xp55"
	known := epoch.New()
	var order []string
	v.OnValue(func() func() {
		end := known.Begin()
		// The vault's lock is held here: the table is the one the mask would use now.
		order = append(order, "begin masked="+v.tableLocked().MaskString(first+" "+second))
		return func() {
			order = append(order, "stored")
			end()
		}
	})

	before := known.Now()
	mustPut(t, v, "LATE_ONE", KindPassword, first, "app.test")
	if want := []string{"begin masked=" + first + " " + second, "stored"}; !slices.Equal(order, want) {
		t.Fatalf("the value was told of in this order: %q, want %q", order, want)
	}
	if known.Fresh(before) || !known.Fresh(known.Now()) {
		t.Fatal("after Put, a stamp from before it is fresh, or the clock is not at rest")
	}
	if got := v.Masker().MaskString(first); strings.Contains(got, first) {
		t.Fatalf("the value is not masked once Put returned: %s", got)
	}

	// The same value again, another value, and a second secret: each is told of.
	order = nil
	mustPut(t, v, "LATE_ONE", KindPassword, first, "app.test")
	mustPut(t, v, "LATE_ONE", KindPassword, second, "app.test")
	mustPut(t, v, "LATE_TWO", KindPassword, first, "app.test")
	if n := len(order); n != 6 {
		t.Fatalf("three values were stored and %d calls were made: %q", n/2, order)
	}

	// What stores no value tells nothing: a refused value, a change of scope, a removal.
	order = nil
	at := known.Now()
	if _, err := v.Put(PutRequest{Name: "LATE_ONE", Kind: Kind("nope"), Value: []byte("whatever-value-1")}); err == nil {
		t.Fatal("a secret of an unknown kind was stored")
	}
	if _, err := v.UpdateScope("LATE_ONE", ScopeUpdate{Domains: StringList("app.test", "other.test")}, ActorCLI); err != nil {
		t.Fatal(err)
	}
	if err := v.Delete("LATE_TWO", ActorCLI); err != nil {
		t.Fatal(err)
	}
	if len(order) != 0 || !known.Fresh(at) {
		t.Fatalf("calls that store no value moved the clock: %q", order)
	}

	// With the hook removed, Put stores as ever.
	v.OnValue(nil)
	mustPut(t, v, "LATE_THREE", KindPassword, "Third-Late-Value-Rs81", "app.test")
	if len(order) != 0 || !known.Fresh(at) {
		t.Fatalf("a removed hook was called: %q", order)
	}
}
