package selfupdate

import (
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/testbin"
)

// CheckFile is the file in the data directory where the daily check keeps what it found.
const CheckFile = "update-check.json"

// Timing of the daily check.
const (
	CheckInterval = 24 * time.Hour
	// A check waits a random extra time in [MinJitter, MaxJitter), so the services of many
	// machines started together do not ask at the same moment.
	MinJitter = time.Minute
	MaxJitter = time.Hour
)

// CheckState is what the last daily check found.
type CheckState struct {
	// CheckedAt is when the check last ran, whether or not it got an answer.
	CheckedAt time.Time `json:"checked_at"`
	// Latest is the newest release it saw, without a "v"; empty when it never got an answer.
	Latest string `json:"latest,omitempty"`
	// Channel is the update channel Latest was found on (stable or beta).
	Channel string `json:"channel,omitempty"`
}

// maxCheckFile bounds the check's file: it is a few dozen bytes.
const maxCheckFile = 4096

// ReadCheck reads the daily check's file in dataDir. Anything but a small regular file (a
// symlink, a FIFO, a directory) is ignored.
func ReadCheck(dataDir string) (CheckState, bool) {
	var st CheckState
	path := filepath.Join(dataDir, CheckFile)
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxCheckFile {
		return st, false
	}
	f, err := os.OpenFile(path, os.O_RDONLY|openNoFollow, 0)
	if err != nil {
		return st, false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return st, false
	}
	b, err := io.ReadAll(io.LimitReader(f, maxCheckFile+1))
	if err != nil || len(b) > maxCheckFile || json.Unmarshal(b, &st) != nil {
		return CheckState{}, false
	}
	return st, true
}

// normChannel is the channel a setting names: beta, or stable for anything else.
func normChannel(ch string) string {
	if ch == "beta" {
		return "beta"
	}
	return "stable"
}

func writeCheck(dataDir string, st CheckState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dataDir, ".update-check-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dataDir, CheckFile))
}

// Newer returns the release the last check saw on channel when it is newer than current. An
// answer from another channel does not count, and the stable channel never offers a
// pre-release.
func (s CheckState) Newer(current, channel string) (Version, bool) {
	channel = normChannel(channel)
	cur, ok1 := ParseVersion(current)
	latest, ok2 := ParseVersion(s.Latest)
	switch {
	case !ok1 || !ok2 || s.Channel != channel || latest.Compare(cur) <= 0:
		return Version{}, false
	case channel == "stable" && latest.Pre != "":
		return Version{}, false
	}
	return latest, true
}

// Notice is the line `status` and `doctor` show for a newer release on channel, or "".
func Notice(dataDir, current, channel string) string {
	st, ok := ReadCheck(dataDir)
	if !ok {
		return ""
	}
	if v, ok := st.Newer(current, channel); ok {
		return "a newer version " + v.String() + " is available: run reya-browser update"
	}
	return ""
}

// CheckEnabled reports whether the daily check may run: update.check is on, the build is a
// release (not "dev"), and the process is not a test.
func CheckEnabled(configured bool, version string) bool {
	return checkEnabled(configured, version, testbin.Running())
}

func checkEnabled(configured bool, version string, inTest bool) bool {
	if !configured || inTest || version == "dev" {
		return false
	}
	_, ok := ParseVersion(version)
	return ok
}

// Checker runs the daily notify-only check. It only asks which release is the newest and
// records the answer; it never downloads or replaces anything, and a failure is silent.
type Checker struct {
	Client  *Client
	Channel string
	DataDir string
	// Now and Rand are the clock and the random source; nil means the real ones. Rand returns a
	// number in [0, n).
	Now  func() time.Time
	Rand func(n int64) int64

	// last is when this checker last asked, kept in memory too: a check whose file cannot be
	// written still waits a day before the next.
	mu   sync.Mutex
	last time.Time
}

func (c *Checker) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// NextDelay is how long to wait before the next check, given when the last one ran: what is
// left of the day since then, plus the jitter.
func NextDelay(last, now time.Time, rnd func(int64) int64) time.Duration {
	if rnd == nil {
		rnd = rand.Int64N
	}
	wait := time.Duration(0)
	if !last.IsZero() {
		switch since := now.Sub(last); {
		case since < 0:
			wait = CheckInterval // the clock went back: wait a full day
		case since < CheckInterval:
			wait = CheckInterval - since
		}
	}
	return wait + MinJitter + time.Duration(rnd(int64(MaxJitter-MinJitter)))
}

// Once checks now and records the result. Without an answer it records only the time, so a
// failing check is not retried before the next day.
func (c *Checker) Once(ctx context.Context) {
	channel := normChannel(c.Channel)
	st, _ := ReadCheck(c.DataDir)
	if st.Channel != channel {
		st = CheckState{Channel: channel} // an answer from another channel is no answer
	}
	st.CheckedAt = c.now().UTC()
	c.mu.Lock()
	c.last = st.CheckedAt
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if v, err := c.Client.Latest(ctx, channel); err == nil {
		st.Latest = v.String()
	}
	_ = writeCheck(c.DataDir, st)
}

// nextDelay is how long Run waits before the next check: a day after the later of the
// recorded check and this checker's own last one, plus the jitter.
func (c *Checker) nextDelay() time.Duration {
	st, _ := ReadCheck(c.DataDir)
	last := st.CheckedAt
	c.mu.Lock()
	if c.last.After(last) {
		last = c.last
	}
	c.mu.Unlock()
	return NextDelay(last, c.now(), c.Rand)
}

// Run checks once a day, at the earliest a day after the last recorded check, until ctx ends.
func (c *Checker) Run(ctx context.Context) {
	for {
		t := time.NewTimer(c.nextDelay())
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		c.Once(ctx)
	}
}
