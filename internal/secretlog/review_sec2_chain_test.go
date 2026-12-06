package secretlog

import (
	"bytes"
	"encoding/json"
	"os"
	"runtime"
	"testing"
)

// The documentation of the secret-use log describes what it is: an append-only file of JSON
// lines readable only by its owner, with no tamper detection (no chained MAC, nothing that would
// notice a row rewritten or removed by someone who can write the file). Earlier rows stay as
// they were written when more are appended, and every row is plain JSON that Read returns.
func TestReviewSecretLogIsAnOwnerOnlyAppendOnlyFile(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	entries := []Entry{
		{Action: ActionUsed, Name: "BANK_PASS", Session: "work", Site: "https://bank.test"},
		{Action: ActionRefused, Name: "BANK_PASS", Session: "work", Site: "https://evil.test", Detail: "SECRET_DOMAIN_DENIED"},
		{Action: ActionUsed, Name: "APP_PASS", Session: "work", Site: "https://app.test"},
	}
	var before []byte
	for i, e := range entries {
		if err := l.Append(e); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(l.Path())
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(raw, before) {
			t.Fatalf("entry %d rewrote the rows before it", i)
		}
		before = raw
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(l.Path())
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("the log is mode %v, want 0600", fi.Mode().Perm())
		}
	}
	lines := bytes.Split(bytes.TrimSpace(before), []byte("\n"))
	if len(lines) != len(entries) {
		t.Fatalf("%d rows for %d entries", len(lines), len(entries))
	}
	for _, line := range lines {
		var row map[string]any
		if err := json.Unmarshal(line, &row); err != nil {
			t.Fatalf("a row is not plain JSON: %s", line)
		}
		for k := range row {
			switch k {
			case "time", "action", "name", "session", "site", "detail":
			default:
				t.Errorf("a row has the field %q, which the documentation does not describe: %s", k, line)
			}
		}
	}
	es, skipped, err := Read(dir, 0)
	if err != nil || skipped != 0 || len(es) != len(entries) {
		t.Fatalf("Read: %d entries, %d skipped, %v", len(es), skipped, err)
	}
	for i, e := range es {
		if e.Name != entries[i].Name || e.Site != entries[i].Site || e.Action != entries[i].Action {
			t.Errorf("row %d reads back as %+v", i, e)
		}
	}
}
