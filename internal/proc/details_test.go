package proc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A read the system does not answer holds no caller past the reader's bound, and costs each
// process instance that bound once in all: a later call does not wait for it again, and gets its
// answer once it has come. Answers are cached by pid and start time, so a process is read once
// in its life; a listing drops the answers of processes it no longer sees.
func TestDetailReaderBoundsAndCachesReads(t *testing.T) {
	t.Parallel()
	const bound = 200 * time.Millisecond
	release := make(chan struct{})
	var mu sync.Mutex
	reads := map[detailKey]int{}
	stuck := detailKey{pid: 7, start: 70}
	r := newDetailReader(func(k detailKey) details {
		mu.Lock()
		reads[k]++
		mu.Unlock()
		if k == stuck {
			<-release
		}
		return details{exe: "/bin/x", args: []string{"x"}, ok: true}
	}, bound, 4)
	count := func(k detailKey) int {
		mu.Lock()
		defer mu.Unlock()
		return reads[k]
	}
	fast := detailKey{pid: 8, start: 80}

	start := time.Now()
	got := r.get([]detailKey{stuck, fast})
	took := time.Since(start)
	if took < bound || took > bound+time.Second {
		t.Errorf("first get took %s, want about %s", took, bound)
	}
	if _, ok := got[stuck]; ok {
		t.Error("the read that does not return was answered")
	}
	if d, ok := got[fast]; !ok || !d.ok || d.exe != "/bin/x" {
		t.Errorf("the other process: %+v, %v", d, ok)
	}

	// The read still hangs: a later call does not wait for it again, and starts no other.
	start = time.Now()
	got = r.get([]detailKey{stuck, fast})
	if took := time.Since(start); took > bound/2 {
		t.Errorf("second get took %s: it waited again for a read past its bound", took)
	}
	if _, ok := got[stuck]; ok || count(stuck) != 1 || count(fast) != 1 {
		t.Errorf("second get: %v; reads %v, want each process read once", got, reads)
	}

	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := r.get([]detailKey{stuck})[stuck]; ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the answer of the read that came late was never kept")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if count(stuck) != 1 {
		t.Errorf("the late read ran %d times, want once", count(stuck))
	}

	// Another instance of the same pid is another process: it is read anew. A listing that no
	// longer sees an instance drops its answer.
	reused := detailKey{pid: 8, start: 81}
	r.get([]detailKey{reused})
	r.keep(map[detailKey]bool{reused: true})
	r.get([]detailKey{fast})
	if count(reused) != 1 || count(fast) != 2 {
		t.Errorf("reads %v: want the reused pid read once and the dropped instance read again", reads)
	}
}

// Many reads that hang at once do not hold a call either: the reads waiting for a free slot
// count their wait from when they were asked for.
func TestDetailReaderBoundsQueuedReads(t *testing.T) {
	t.Parallel()
	const bound = 150 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	r := newDetailReader(func(detailKey) details { <-release; return details{ok: true} }, bound, 2)
	keys := make([]detailKey, 10)
	for i := range keys {
		keys[i] = detailKey{pid: i + 1, start: 1}
	}
	start := time.Now()
	if got := r.get(keys); len(got) != 0 {
		t.Errorf("got %v from reads that never return", got)
	}
	if took := time.Since(start); took > bound+time.Second {
		t.Errorf("get took %s, want about %s", took, bound)
	}
}

// The cached argv is the reader's: a caller changing its copy changes no other.
func TestDetailsApplyCopiesArgs(t *testing.T) {
	d := details{exe: "/bin/x", args: []string{"x", "--a"}, ok: true}
	var p Process
	d.apply(&p)
	p.Args[1] = "--b"
	if d.args[1] != "--a" || p.Cmdline != "x --a" || p.Exe != "/bin/x" {
		t.Errorf("apply: %+v, cached %v", p, d.args)
	}
}

// blockingSys is a process table whose listing does not return until it is released, as a
// listing does when the system is slow to answer for some process.
type blockingSys struct {
	*memSys
	release chan struct{}
	lists   atomic.Int32
}

func (s *blockingSys) list() ([]Process, error) {
	if s.lists.Add(1) > 1 {
		<-s.release
	}
	return s.memSys.list()
}

// A sweep whose listing hangs ends when its context does: it does not hold its caller (a close,
// a create that evicts a session) past the time it was given. A sweep given no time lists
// nothing.
func TestKillByUserDataDirEndsWithItsContextWhileAListingHangs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := profileDir(t, root, "p")
	browser := Process{PID: 4242, PPID: 1, Start: 1, Args: []string{"/opt/chrome", "--user-data-dir=" + dir}}
	sys := &blockingSys{memSys: newMemSys(browser), release: make(chan struct{})} // its process ignores every signal
	defer close(sys.release)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	rep, err := killByUserDataDir(ctx, sys, dir, KillOptions{Roots: []string{root}, TermGrace: 50 * time.Millisecond, KillGrace: 50 * time.Millisecond})
	took := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) || rep.ConfirmedGone {
		t.Errorf("sweep: %+v, %v; want the deadline's error and nothing confirmed", rep, err)
	}
	if took > 300*time.Millisecond+time.Second {
		t.Errorf("sweep took %s with a listing that hangs, want about 300ms", took)
	}

	done, stop := context.WithCancel(context.Background())
	stop()
	before := sys.lists.Load()
	if _, err := killByUserDataDir(done, sys, dir, KillOptions{Roots: []string{root}}); !errors.Is(err, context.Canceled) {
		t.Errorf("sweep with no time left: %v, want the context's error", err)
	}
	if sys.lists.Load() != before {
		t.Error("a sweep with no time left listed processes")
	}
}

// Another process's spelling of a directory is resolved once per matcher, however often the
// matcher looks at it, and still matches through a symlink.
func TestDirMatcherResolvesEachSpellingOnce(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	dir := filepath.Join(base, "real")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Skipf("no symlink: %v", err)
	}
	m := NewDirMatcher(dir)
	other := "--user-data-dir=" + filepath.Join(base, "other")
	for range 3 {
		if !m.MatchArg("--user-data-dir=" + link) {
			t.Fatal("the symlinked spelling does not match")
		}
		if m.MatchArg(other) {
			t.Fatal("another directory matches")
		}
	}
	m.resolved.mu.Lock()
	keys := make([]string, 0, len(m.resolved.m))
	for k := range m.resolved.m {
		keys = append(keys, k)
	}
	m.resolved.mu.Unlock()
	slices.Sort(keys)
	want := []string{filepath.Join(base, "link"), filepath.Join(base, "other")}
	slices.Sort(want)
	if !slices.Equal(keys, want) {
		t.Errorf("resolved spellings %v, want %v", keys, want)
	}
}
