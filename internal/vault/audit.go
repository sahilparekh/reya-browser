package vault

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	auditMaxSize   = 10 << 20 // rotate audit.jsonl at 10 MiB
	auditKeep      = 5        // audit.jsonl.1 … .5
	maxPurposeLen  = 300
	maxAuditLine   = 64 << 10
	auditFieldsMax = 512 // cap for free-text fields other than purpose
)

// AuditEvent is the kind of an audit row.
type AuditEvent string

// Audit events.
const (
	AuditUse         AuditEvent = "use"
	AuditRefuse      AuditEvent = "refuse"
	AuditAdd         AuditEvent = "add"
	AuditUpdate      AuditEvent = "update"
	AuditScope       AuditEvent = "scope"
	AuditDelete      AuditEvent = "delete"
	AuditRotateValue AuditEvent = "rotate_value"
	AuditRotateKey   AuditEvent = "rotate_key"
	AuditRequest     AuditEvent = "request"
	AuditFulfil      AuditEvent = "fulfil"
	AuditDecline     AuditEvent = "decline"
	AuditKeyConflict AuditEvent = "key_conflict"
)

// AuditEntry is one row of audit.jsonl. It never holds a value. Rows are chained:
// MAC = HMAC-SHA256(audit key, Prev || canonical JSON of the row without MAC), and
// Prev is the MAC of the row before, so editing, removing or reordering rows is
// detected by VerifyAudit.
type AuditEntry struct {
	Seq         uint64     `json:"seq"`
	TS          time.Time  `json:"ts"`
	Event       AuditEvent `json:"event"`
	Name        string     `json:"name,omitempty"`
	Kind        Kind       `json:"kind,omitempty"`
	Session     string     `json:"session,omitempty"`
	Tab         string     `json:"tab,omitempty"`
	Agent       string     `json:"agent,omitempty"`
	Actor       Actor      `json:"actor,omitempty"`
	Action      Action     `json:"action,omitempty"`
	Origin      string     `json:"origin,omitempty"`
	FrameOrigin string     `json:"frame_origin,omitempty"`
	TopOrigin   string     `json:"top_origin,omitempty"`
	Result      string     `json:"result"`
	RequestID   string     `json:"request_id,omitempty"`
	Purpose     string     `json:"purpose,omitempty"`
	Detail      string     `json:"detail,omitempty"`
	Prev        string     `json:"prev"`
	MAC         string     `json:"mac,omitempty"`
}

func (e *AuditEntry) macOver(key []byte) string {
	c := *e
	c.MAC = ""
	body, _ := json.Marshal(&c)
	m := hmac.New(sha256.New, key)
	m.Write([]byte(c.Prev))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// auditLog appends chained rows to audit.jsonl.
type auditLog struct {
	mu       sync.Mutex
	dir      string
	key      []byte
	f        *os.File
	size     int64
	seq      uint64
	prev     string
	readOnly bool
	log      *slog.Logger
	anchor   *anchor // records the newest row in head.json
}

func auditPath(dir string, n int) string {
	if n == 0 {
		return filepath.Join(dir, fileAudit)
	}
	return filepath.Join(dir, fileAudit+"."+strconv.Itoa(n))
}

func openAudit(dir string, key []byte, readOnly bool, log *slog.Logger, anc *anchor) (*auditLog, error) {
	a := &auditLog{dir: dir, readOnly: readOnly, log: log, anchor: anc}
	a.setKey(key)
	// Continue the chain from the newest row on disk.
	for n := 0; n <= auditKeep; n++ {
		last, ok := lastAuditRow(auditPath(dir, n))
		if ok {
			a.seq, a.prev = last.Seq, last.MAC
			break
		}
	}
	// Rows cut off the end (or the whole log deleted) while we were not running:
	// say so, and continue numbering after the anchored row, so the gap stays
	// visible to VerifyAudit instead of new rows chaining on seamlessly.
	if anc != nil {
		if seq, mac := anc.audit(); seq > a.seq {
			log.Error("vault: the audit log ends before the last row this vault wrote; rows were removed",
				"last_on_disk", a.seq, "last_written", seq)
			a.seq, a.prev = seq, mac
		}
	}
	return a, nil
}

func (a *auditLog) setKey(key []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	wipe(a.key)
	if key == nil {
		a.key = nil
		return
	}
	a.key = append([]byte(nil), key...)
}

// lastAuditRow returns the last parseable row of a file.
func lastAuditRow(path string) (AuditEntry, bool) {
	f, err := os.Open(path)
	if err != nil {
		return AuditEntry{}, false
	}
	defer f.Close()
	var last AuditEntry
	found := false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 4096), maxAuditLine)
	for sc.Scan() {
		var e AuditEntry
		if json.Unmarshal(sc.Bytes(), &e) == nil && e.Seq > 0 {
			last, found = e, true
		}
	}
	return last, found
}

func (a *auditLog) openFile() error {
	path := auditPath(a.dir, 0)
	f, err := openPrivateFile(path, os.O_RDWR|os.O_APPEND|os.O_CREATE, a.log)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	a.f, a.size = f, fi.Size()
	if a.size > 0 {
		// A crash may have left a torn last line; start ours on a fresh line.
		buf := make([]byte, 1)
		if _, err := f.ReadAt(buf, a.size-1); err == nil && buf[0] != '\n' {
			n, _ := f.Write([]byte("\n"))
			a.size += int64(n)
		}
	}
	return nil
}

func (a *auditLog) rotate() error {
	if a.f != nil {
		a.f.Close()
		a.f = nil
	}
	os.Remove(auditPath(a.dir, auditKeep))
	for n := auditKeep - 1; n >= 0; n-- {
		if err := os.Rename(auditPath(a.dir, n), auditPath(a.dir, n+1)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return a.openFile()
}

// append fills Seq, TS, Prev and MAC and writes the row. Rows are not fsynced one by
// one; a crash may lose the last rows, which VerifyAudit then cannot notice, but it
// never leaves a forged chain.
func (a *auditLog) append(e AuditEntry, now time.Time) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.readOnly {
		return nil // read-only openers (hooks) never use or change secrets
	}
	if a.key == nil {
		return newErr(CodeCorrupt, "the audit key is unreadable")
	}
	if a.f == nil {
		if err := a.openFile(); err != nil {
			return wrapErr(err, CodePermissions, "cannot open the audit log")
		}
	}
	e.Seq = a.seq + 1
	e.TS = now.UTC().Truncate(time.Microsecond)
	e.Prev = a.prev
	e.Purpose = truncRunes(e.Purpose, maxPurposeLen)
	for _, p := range []*string{&e.Name, &e.Session, &e.Tab, &e.Agent, &e.Origin, &e.FrameOrigin, &e.TopOrigin, &e.Result, &e.RequestID, &e.Detail} {
		*p = truncRunes(*p, auditFieldsMax)
	}
	e.MAC = e.macOver(a.key)
	line, err := json.Marshal(&e)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if a.size > 0 && a.size+int64(len(line)) > auditMaxSize {
		if err := a.rotate(); err != nil {
			return wrapErr(err, CodePermissions, "cannot rotate the audit log")
		}
	}
	n, err := a.f.Write(line)
	a.size += int64(n)
	if err != nil {
		return wrapErr(err, CodePermissions, "cannot write the audit log")
	}
	a.seq, a.prev = e.Seq, e.MAC
	if a.anchor != nil {
		a.anchor.setAudit(e.Seq, e.MAC)
	}
	return nil
}

func (a *auditLog) close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	wipe(a.key)
	a.key = nil
	if a.f != nil {
		err := a.f.Close()
		a.f = nil
		return err
	}
	return nil
}

func truncRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}

// auditLocked masks free text, appends a row and logs failures. Every caller-supplied
// string is masked, including the name: an agent may put a value where a name
// belongs. Caller holds v.mu (read or write).
func (v *Vault) auditLocked(e AuditEntry) error {
	t := v.tableLocked()
	for _, p := range []*string{&e.Name, &e.Session, &e.Tab, &e.Agent, &e.Origin, &e.FrameOrigin, &e.TopOrigin, &e.RequestID, &e.Purpose, &e.Detail} {
		*p = t.MaskString(*p)
	}
	if err := v.audit.append(e, v.now()); err != nil {
		v.log.Error("vault: cannot write an audit row", "event", string(e.Event), "name", e.Name)
		return err
	}
	return nil
}

// Audit appends a row for events recorded outside this file (requests, fulfilment,
// basic auth). Seq, TS, Prev and MAC are filled in.
func (v *Vault) Audit(e AuditEntry) error {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.closed {
		return errClosed
	}
	return v.auditLocked(e)
}

// AuditFilter selects audit rows.
type AuditFilter struct {
	Name    string
	Session string
	Since   time.Time
	Limit   int // newest rows kept; <= 0 means 1000
}

// AuditRows returns matching rows, oldest first.
func (v *Vault) AuditRows(f AuditFilter) ([]AuditEntry, error) {
	if f.Limit <= 0 {
		f.Limit = 1000
	}
	var out []AuditEntry
	err := forEachAuditLine(v.dir, func(_ string, _ int, line []byte) bool {
		var e AuditEntry
		if json.Unmarshal(line, &e) != nil {
			return true
		}
		if (f.Name != "" && e.Name != f.Name) || (f.Session != "" && e.Session != f.Session) ||
			(!f.Since.IsZero() && e.TS.Before(f.Since)) {
			return true
		}
		out = append(out, e)
		if len(out) > 2*f.Limit {
			out = append(out[:0], out[len(out)-f.Limit:]...)
		}
		return true
	})
	if len(out) > f.Limit {
		out = out[len(out)-f.Limit:]
	}
	return out, err
}

// forEachAuditLine calls fn for every line of the audit files, oldest file first.
func forEachAuditLine(dir string, fn func(file string, line int, b []byte) bool) error {
	for n := auditKeep; n >= 0; n-- {
		path := auditPath(dir, n)
		f, err := os.Open(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		r := bufio.NewReaderSize(f, 64<<10)
		lineNo := 0
		for {
			b, err := r.ReadBytes('\n')
			if len(b) > 0 {
				lineNo++
				if !fn(filepath.Base(path), lineNo, bytes.TrimRight(b, "\n")) {
					f.Close()
					return nil
				}
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				f.Close()
				return err
			}
		}
		f.Close()
	}
	return nil
}

// AuditVerifyResult is the outcome of VerifyAudit. When OK is false, File and Line
// name the first row that fails, and Problem says why.
type AuditVerifyResult struct {
	OK      bool   `json:"ok"`
	Rows    int    `json:"rows"`
	File    string `json:"file,omitempty"`
	Line    int    `json:"line,omitempty"`
	Seq     uint64 `json:"seq,omitempty"`
	Problem string `json:"problem,omitempty"`
}

// VerifyAudit checks the MAC chain over all audit files.
func (v *Vault) VerifyAudit() (AuditVerifyResult, error) {
	v.mu.RLock()
	key := append([]byte(nil), v.auditKey...)
	closed := v.closed
	v.mu.RUnlock()
	defer wipe(key)
	if closed {
		return AuditVerifyResult{}, errClosed
	}
	if len(key) == 0 {
		return AuditVerifyResult{}, newErr(CodeCorrupt, "the audit key is unreadable")
	}
	var seq uint64
	var mac string
	if v.anchor != nil {
		seq, mac = v.anchor.audit()
	}
	return verifyAuditDir(v.dir, key, seq, mac)
}

// verifyAuditDir checks the chain, and that it reaches the anchored row (seq, mac)
// with that row unchanged: rows removed from the end, or a deleted log, fail.
func verifyAuditDir(dir string, key []byte, anchorSeq uint64, anchorMAC string) (AuditVerifyResult, error) {
	res := AuditVerifyResult{OK: true}
	var lastSeq uint64
	var lastMAC string
	first := true
	anchorSeen := false
	fail := func(file string, line int, seq uint64, problem string) bool {
		res = AuditVerifyResult{OK: false, Rows: res.Rows, File: file, Line: line, Seq: seq, Problem: problem}
		return false
	}
	err := forEachAuditLine(dir, func(file string, line int, b []byte) bool {
		if len(bytes.TrimSpace(b)) == 0 {
			return fail(file, line, 0, "empty line")
		}
		var e AuditEntry
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&e); err != nil || dec.More() {
			return fail(file, line, 0, "malformed row (edited, or torn by a crash)")
		}
		if !first {
			if e.Seq != lastSeq+1 {
				return fail(file, line, e.Seq, fmt.Sprintf("sequence jumps from %d to %d (rows removed or reordered)", lastSeq, e.Seq))
			}
			if !hmac.Equal([]byte(e.Prev), []byte(lastMAC)) {
				return fail(file, line, e.Seq, "chain broken: prev does not match the row before")
			}
		} else if e.Seq == 1 && e.Prev != "" {
			return fail(file, line, e.Seq, "first row has a prev link")
		}
		want := e.macOver(key)
		if !hmac.Equal([]byte(want), []byte(e.MAC)) {
			return fail(file, line, e.Seq, "MAC mismatch (row edited)")
		}
		if anchorSeq > 0 && e.Seq == anchorSeq {
			if !hmac.Equal([]byte(e.MAC), []byte(anchorMAC)) {
				return fail(file, line, e.Seq, "the row differs from the one this vault wrote")
			}
			anchorSeen = true
		}
		first, lastSeq, lastMAC = false, e.Seq, e.MAC
		res.Rows++
		return true
	})
	if err != nil {
		return AuditVerifyResult{}, err
	}
	if res.OK && anchorSeq > 0 && !anchorSeen {
		if lastSeq < anchorSeq {
			res = AuditVerifyResult{Rows: res.Rows, Seq: lastSeq, File: fileAudit, Problem: fmt.Sprintf(
				"the log ends at row %d but this vault wrote rows up to %d (rows removed from the end, or the log deleted)", lastSeq, anchorSeq)}
		} else {
			res = AuditVerifyResult{Rows: res.Rows, Seq: anchorSeq, File: fileAudit, Problem: fmt.Sprintf(
				"row %d, the last this vault recorded, is missing", anchorSeq)}
		}
	}
	return res, nil
}

// usageEntry is the cosmetic per-secret usage summary kept in usage.json.
type usageEntry struct {
	LastUsedAt time.Time `json:"last_used_at"`
	UseCount   uint64    `json:"use_count"`
}

// usageStore keeps usage.json. It is not authenticated; the audit log is the record.
type usageStore struct {
	mu   sync.Mutex
	path string
	m    map[string]usageEntry
	log  *slog.Logger
}

func loadUsage(path string, log *slog.Logger) *usageStore {
	u := &usageStore{path: path, m: map[string]usageEntry{}, log: log}
	if b, _, err := readPrivateFile(path, maxFileSize, log); err == nil {
		if json.Unmarshal(b, &u.m) != nil {
			u.m = map[string]usageEntry{}
		}
	}
	return u
}

func (u *usageStore) get(name string) (usageEntry, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	e, ok := u.m[name]
	return e, ok
}

func (u *usageStore) record(name string, t time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()
	e := u.m[name]
	e.LastUsedAt, e.UseCount = t.Truncate(time.Second), e.UseCount+1
	u.m[name] = e
	u.saveLocked()
}

func (u *usageStore) remove(name string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, ok := u.m[name]; ok {
		delete(u.m, name)
		u.saveLocked()
	}
}

func (u *usageStore) saveLocked() {
	b, err := json.MarshalIndent(u.m, "", "  ")
	if err == nil {
		err = writeFileAtomic(u.path, append(b, '\n'), false)
	}
	if err != nil {
		u.log.Warn("vault: cannot write usage.json", "path", u.path)
	}
}
