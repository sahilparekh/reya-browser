package proc

import (
	"slices"
	"sync"
	"time"
)

// detailKey names one process instance: its pid and its start time (Process.Start). A pid
// reused by another process has another start time, so it is another key.
type detailKey struct {
	pid   int
	start uint64
}

// details is what a slow read of one process found: its executable and its exact argv. ok is
// false when the read failed (the process could not be opened again, its identity changed, or
// the system refused the read); that answer is kept too, so the read is not tried again for the
// same instance.
type details struct {
	exe  string
	args []string
	ok   bool
}

// apply copies the details into p.
func (d details) apply(p *Process) {
	if d.exe != "" {
		p.Exe = d.exe
	}
	if len(d.args) > 0 {
		p.Args = slices.Clone(d.args) // the cached slice is shared
		p.Cmdline = joinArgs(d.args)
	}
}

// Bounds of detailReader.
const (
	// detailTimeout is how long any caller waits, in all, for one process instance's read. A read
	// takes microseconds when the system answers; one that takes longer is left to finish on its
	// own, and until it has, the process is listed without its argv.
	detailTimeout = time.Second
	// detailWorkers bounds the reads running at once.
	detailWorkers = 16
	// detailCacheMax bounds the reads kept. Listings drop the processes they no longer see, so
	// the cache stays near the size of the process table; the bound only matters for a program
	// that looks at single processes and never lists.
	detailCacheMax = 4096
)

// detailReader reads, off the calling goroutine and with a bounded wait, the parts of a process
// that the system can be slow to answer for (on Windows: its image name and command line, which
// are read from the process itself; a process being torn down on a loaded machine can keep such
// a read waiting for a long time). Each instance is read once in its life: the answer is cached
// by pid and start time, so a listing repeated every few milliseconds, as a sweep does, reads
// only the processes it has not seen before. A read still running is shared by every caller
// that needs it, and is waited for at most detailTimeout from the moment it began, whoever
// waits: a read that hangs costs each process instance one detailTimeout in all, not one per
// listing.
type detailReader struct {
	read    func(detailKey) details
	timeout time.Duration
	slots   chan struct{}

	mu       sync.Mutex
	cache    map[detailKey]details
	inflight map[detailKey]*pendingRead
}

// pendingRead is a read that has not finished.
type pendingRead struct {
	done    chan struct{}
	started time.Time
}

func newDetailReader(read func(detailKey) details, timeout time.Duration, workers int) *detailReader {
	return &detailReader{
		read: read, timeout: timeout, slots: make(chan struct{}, workers),
		cache: map[detailKey]details{}, inflight: map[detailKey]*pendingRead{},
	}
}

// get returns the details of each key that could be read within the bound. A key missing from
// the result was not read in time (its read goes on, and a later call gets its answer).
func (r *detailReader) get(keys []detailKey) map[detailKey]details {
	out := make(map[detailKey]details, len(keys))
	var wait []detailKey
	var pending []*pendingRead
	r.mu.Lock()
	for _, k := range keys {
		if d, ok := r.cache[k]; ok {
			out[k] = d
			continue
		}
		pr := r.inflight[k]
		if pr == nil {
			pr = &pendingRead{done: make(chan struct{}), started: time.Now()}
			r.inflight[k] = pr
			go r.run(k, pr)
		}
		wait, pending = append(wait, k), append(pending, pr)
	}
	r.mu.Unlock()

	for i, k := range wait {
		if !waitUntil(pending[i].done, pending[i].started.Add(r.timeout)) {
			continue
		}
		r.mu.Lock()
		d, ok := r.cache[k]
		r.mu.Unlock()
		if ok {
			out[k] = d
		}
	}
	return out
}

// run reads one key once a slot is free, caches the answer and wakes the callers waiting.
func (r *detailReader) run(k detailKey, pr *pendingRead) {
	r.slots <- struct{}{}
	d := r.read(k)
	<-r.slots
	r.mu.Lock()
	if len(r.cache) >= detailCacheMax {
		clear(r.cache)
	}
	r.cache[k] = d
	delete(r.inflight, k)
	r.mu.Unlock()
	close(pr.done)
}

// keep drops the cached answers of every process not in live (a full listing): those processes
// have ended, and their pids may be reused.
func (r *detailReader) keep(live map[detailKey]bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.cache {
		if !live[k] {
			delete(r.cache, k)
		}
	}
}

// waitUntil waits for done until deadline and reports whether it was closed.
func waitUntil(done <-chan struct{}, deadline time.Time) bool {
	select {
	case <-done:
		return true
	default:
	}
	d := time.Until(deadline)
	if d <= 0 {
		return false
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}
