package vault

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Test06AUDIT01: a login that fills user and
// password on app.test (story S1) and a phishing attempt on evil.test (story S5)
// write exactly two use rows and one refuse row, and no row holds a value.
func Test06AUDIT01(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	putCanaries(t, v)
	ctx := context.Background()
	use := Use{Session: "s1", Agent: "claude-code", Tab: "t1", Origins: []string{"https://app.test"}, Action: ActionFill}

	for _, ph := range []string{"<secret>APP_USER</secret>", "<secret>APP_PASSWORD</secret>"} {
		segs, err := v.Expand(ctx, ExpandRequest{Use: use, Text: ph})
		if err != nil {
			t.Fatal(err)
		}
		if len(segs) != 1 || !segs[0].IsSecret() {
			t.Fatalf("segments: %d", len(segs))
		}
		WipeSegments(segs)
	}
	phish := use
	phish.Origins = []string{"https://evil.test/phish?u=1"}
	_, err := v.Expand(ctx, ExpandRequest{Use: phish, Text: "<secret>APP_PASSWORD</secret>"})
	wantCode(t, err, CodeDomainDenied)
	if !errorsIsRefused(err) {
		t.Fatal("refusal does not wrap ErrRefused")
	}

	rows, err := v.AuditRows(AuditFilter{})
	if err != nil {
		t.Fatal(err)
	}
	counts := map[AuditEvent]int{}
	for _, r := range rows {
		counts[r.Event]++
	}
	if counts[AuditUse] != 2 || counts[AuditRefuse] != 1 || counts[AuditAdd] != len(canaries) {
		t.Fatalf("audit events = %v", counts)
	}
	last := rows[len(rows)-1]
	if last.Event != AuditRefuse || last.Name != "APP_PASSWORD" || last.Result != string(CodeDomainDenied) ||
		last.Origin != "https://evil.test" || last.Session != "s1" || last.Agent != "claude-code" {
		t.Fatalf("refuse row = %+v", last)
	}
	if rows[len(rows)-2].Kind != KindPassword || rows[len(rows)-2].Action != ActionFill {
		t.Fatalf("use row = %+v", rows[len(rows)-2])
	}

	if hits := sweepDir(t, e.dir, allForms()); len(hits) > 0 {
		t.Fatalf("canary forms in vault dir: %v", hits)
	}
	if m, _ := v.Describe("APP_PASSWORD"); m.UseCount != 1 || m.LastUsedAt == nil {
		t.Fatalf("usage not recorded: count=%d", m.UseCount)
	}
	res, err := v.VerifyAudit()
	if err != nil || !res.OK || res.Rows != len(rows) {
		t.Fatalf("verify: %+v %v", res, err)
	}
}

// Test06AUDIT02: editing one row breaks verification at exactly
// that line; removing a row is detected as well.
func Test06AUDIT02(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	mustPut(t, v, "APP_PASSWORD", KindPassword, canary("APP_PASSWORD"), "app.test")
	for i := 0; i < 4; i++ {
		p, err := v.Resolve("APP_PASSWORD", Use{Session: "s1", Origins: []string{"https://app.test"}, Action: ActionType})
		if err != nil {
			t.Fatal(err)
		}
		p.Wipe()
	}
	res, err := v.VerifyAudit()
	if err != nil || !res.OK || res.Rows != 5 {
		t.Fatalf("clean verify: %+v %v", res, err)
	}

	path := filepath.Join(e.dir, fileAudit)
	orig, _ := os.ReadFile(path)
	lines := bytes.Split(bytes.TrimRight(orig, "\n"), []byte("\n"))

	// Edit line 3: claim the use was by another session.
	edited := bytes.Replace(lines[2], []byte(`"session":"s1"`), []byte(`"session":"s2"`), 1)
	if bytes.Equal(edited, lines[2]) {
		t.Fatal("test row has no session")
	}
	writeLines := func(ls [][]byte) {
		os.WriteFile(path, append(bytes.Join(ls, []byte("\n")), '\n'), 0o600)
	}
	ls := append([][]byte{}, lines...)
	ls[2] = edited
	writeLines(ls)
	res, err = v.VerifyAudit()
	if err != nil || res.OK || res.Line != 3 || res.File != fileAudit || res.Seq != 3 || !strings.Contains(res.Problem, "MAC") {
		t.Fatalf("edited row: %+v %v", res, err)
	}

	// Recomputing a MAC without the key is not possible; changing mac too still fails.
	var row AuditEntry
	json.Unmarshal(edited, &row)
	row.MAC = strings.Repeat("0", 64)
	forged, _ := json.Marshal(row)
	ls[2] = forged
	writeLines(ls)
	if res, _ = v.VerifyAudit(); res.OK || res.Line != 3 {
		t.Fatalf("forged row: %+v", res)
	}

	// Remove line 2.
	writeLines(append([][]byte{lines[0]}, lines[2:]...))
	if res, _ = v.VerifyAudit(); res.OK || res.Line != 2 || !strings.Contains(res.Problem, "sequence") {
		t.Fatalf("removed row: %+v", res)
	}

	// An unknown field is reported as malformed.
	ls = append([][]byte{}, lines...)
	ls[1] = bytes.Replace(lines[1], []byte(`{`), []byte(`{"extra":1,`), 1)
	writeLines(ls)
	if res, _ = v.VerifyAudit(); res.OK || res.Line != 2 {
		t.Fatalf("extra field: %+v", res)
	}

	// Restore, and the chain continues across reopen.
	writeLines(lines)
	v.Close()
	v = e.open()
	defer v.Close()
	p, err := v.Resolve("APP_PASSWORD", Use{Origins: []string{"https://app.test"}})
	if err != nil {
		t.Fatal(err)
	}
	p.Wipe()
	if res, _ = v.VerifyAudit(); !res.OK || res.Rows != 6 {
		t.Fatalf("after reopen: %+v", res)
	}
}

func TestAuditRotationKeepsChain(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	mustPut(t, v, "APP_PASSWORD", KindPassword, canary("APP_PASSWORD"), "app.test")
	long := strings.Repeat("p", maxPurposeLen+50)
	// Fill past one rotation with wide rows.
	n := 0
	for st, _ := os.Stat(auditPath(e.dir, 1)); st == nil; st, _ = os.Stat(auditPath(e.dir, 1)) {
		if err := v.Audit(AuditEntry{Event: AuditRequest, Name: "APP_PASSWORD", Purpose: long, Detail: strings.Repeat("d", 400), Result: "ok"}); err != nil {
			t.Fatal(err)
		}
		n++
		if n > 200000 {
			t.Fatal("audit never rotated")
		}
	}
	res, err := v.VerifyAudit()
	if err != nil || !res.OK || res.Rows != n+1 {
		t.Fatalf("verify across rotation: %+v %v (rows written %d)", res, err, n+1)
	}
	rows, _ := v.AuditRows(AuditFilter{Limit: 1})
	if len(rows) != 1 || len([]rune(rows[0].Purpose)) != maxPurposeLen {
		t.Fatalf("purpose not capped")
	}
}

func TestAuditMasksPurpose(t *testing.T) {
	e := newEnv(t)
	v := e.open()
	defer v.Close()
	mustPut(t, v, "APP_API_KEY", KindAPIKey, canary("APP_API_KEY"), "app.test")
	if err := v.Audit(AuditEntry{Event: AuditRequest, Name: "NEW_KEY", Purpose: "use " + canary("APP_API_KEY") + " please", Result: "ok"}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(e.dir, fileAudit))
	if bytes.Contains(b, []byte(canary("APP_API_KEY"))) || !bytes.Contains(b, []byte(Marker("APP_API_KEY"))) {
		t.Fatal("purpose not masked in audit row")
	}

	// An agent that puts a value where the name goes: the refusal row is masked.
	mustPut(t, v, "APP_PW", KindPassword, "SuperSecretPw123", "app.test")
	_, err := v.Expand(context.Background(), ExpandRequest{
		Use: Use{Origins: []string{"https://app.test"}}, Text: "<secret>SuperSecretPw123</secret>"})
	wantCode(t, err, CodeUnknown)
	b, _ = os.ReadFile(filepath.Join(e.dir, fileAudit))
	if bytes.Contains(bytes.ToLower(b), []byte("supersecretpw123")) {
		t.Fatal("a value used as a name reached the audit log")
	}
}
