package proc

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// RunRecordSubdir is the directory, under the daemon's run dir, that holds one record per browser.
const RunRecordSubdir = "browsers"

// RunRecord describes a browser the daemon started. It is written after the CDP handshake and
// removed once the browser's exit is confirmed. A restarted daemon reads the records it finds to
// reap browsers a crashed predecessor left behind.
type RunRecord struct {
	Session     string    `json:"session"`
	PID         int       `json:"pid"`
	PGID        int       `json:"pgid"`
	ProcStart   uint64    `json:"proc_start,omitempty"` // Process.Start of PID at launch; guards against pid reuse
	UserDataDir string    `json:"user_data_dir"`
	Engine      string    `json:"engine"`
	Exe         string    `json:"exe"`
	DaemonPID   int       `json:"daemon_pid"`
	StartedAt   time.Time `json:"started_at"`
	Owned       bool      `json:"owned"` // false for attached browsers, which are never killed
}

var sessionNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func recordPath(dir, session string) (string, error) {
	if !sessionNameRE.MatchString(session) || strings.Contains(session, "..") {
		return "", fmt.Errorf("invalid session name %q for a run record", session)
	}
	return filepath.Join(dir, session+".json"), nil
}

// WriteRunRecord atomically writes r to <dir>/<r.Session>.json with mode 0600, creating dir
// (mode 0700) if needed. dir is normally filepath.Join(runDir, RunRecordSubdir).
func WriteRunRecord(dir string, r RunRecord) error {
	path, err := recordPath(dir, r.Session)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-"+r.Session+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ReadRunRecords returns every record in dir, sorted by file name. A missing dir yields no
// records. Unreadable or corrupt files are skipped and reported in the joined error, while the
// valid records are still returned.
func ReadRunRecords(dir string) ([]RunRecord, error) {
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var recs []RunRecord
	var errs []error
	for _, e := range ents {
		name := e.Name()
		if !e.Type().IsRegular() || !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var r RunRecord
		if err := json.Unmarshal(data, &r); err != nil {
			errs = append(errs, fmt.Errorf("run record %s: %w", name, err))
			continue
		}
		recs = append(recs, r)
	}
	return recs, errors.Join(errs...)
}

// RemoveRunRecord deletes the record of session. A missing record is not an error.
func RemoveRunRecord(dir, session string) error {
	path, err := recordPath(dir, session)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// LiveProcess reports whether the browser a record describes is still running: the pid exists,
// is not a zombie, has the recorded start time (when one was recorded) and was started with the
// recorded user-data-dir.
func LiveProcess(r RunRecord) (Process, bool) {
	return liveProcess(osSys{}, r)
}

func liveProcess(sys system, r RunRecord) (Process, bool) {
	if r.PID <= 1 || r.UserDataDir == "" {
		return Process{}, false
	}
	p, err := sys.info(r.PID)
	if err != nil || p.Zombie {
		return Process{}, false
	}
	if r.ProcStart != 0 && p.Start != 0 && p.Start != r.ProcStart {
		return Process{}, false
	}
	if !NewDirMatcher(r.UserDataDir).Match(p) {
		return Process{}, false
	}
	return p, true
}
