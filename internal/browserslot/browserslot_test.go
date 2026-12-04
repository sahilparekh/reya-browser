package browserslot

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestSlotsAreExclusive(t *testing.T) {
	dir := t.TempDir()
	var held, most atomic.Int32
	done := make(chan struct{})
	for range 6 {
		go func() {
			defer func() { done <- struct{}{} }()
			release, err := acquire(dir, 2, 10*time.Second)
			if err != nil {
				t.Error(err)
				return
			}
			n := held.Add(1)
			for {
				m := most.Load()
				if n <= m || most.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(30 * time.Millisecond)
			held.Add(-1)
			release()
		}()
	}
	for range 6 {
		<-done
	}
	if m := most.Load(); m < 1 || m > 2 {
		t.Errorf("%d held at once", m)
	}
	if _, err := acquire(dir, 0, 0); err == nil {
		t.Error("zero slots acquired")
	}
	t.Setenv("REYA_BROWSER_TEST_BROWSERS", "3")
	if Slots() != 3 {
		t.Error("override ignored")
	}
}
