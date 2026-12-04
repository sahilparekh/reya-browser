package vault

import (
	"context"
	"testing"
)

// A proxy login is resolved with its own action: a password, or the two fields of a basic_auth
// secret, and the audit says what it was used for.
func TestProxyAuthAction(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	putCanaries(t, v)
	use := Use{Session: "s1", Origins: []string{"https://app.test"}, Action: ActionProxyAuth, Actor: ActorAgent}
	for _, ph := range []string{"<secret>APP_PASSWORD</secret>", "<secret>APP_BASIC.username</secret>:<secret>APP_BASIC.password</secret>"} {
		segs, err := v.Expand(context.Background(), ExpandRequest{Use: use, Text: ph})
		if err != nil {
			t.Fatalf("%s: %v", ph, err)
		}
		WipeSegments(segs)
	}
	rows, err := v.AuditRows(AuditFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if last := rows[len(rows)-1]; last.Event != AuditUse || last.Action != ActionProxyAuth {
		t.Fatalf("last row = %+v", last)
	}
}
