package events

import (
	"sync"
	"testing"
)

func TestCursors(t *testing.T) {
	c := NewCursors()
	if _, ok := c.Get("c1", "s"); ok {
		t.Fatal("unexpected cursor")
	}
	c.Advance("c1", "s", 10)
	c.Advance("c1", "s", 5) // never backwards
	c.Advance("c1", "s2", 3)
	c.Advance("c2", "s", 7)
	if v, ok := c.Get("c1", "s"); !ok || v != 10 {
		t.Fatalf("c1/s = %d %v", v, ok)
	}
	c.ForgetSession("s")
	if _, ok := c.Get("c2", "s"); ok {
		t.Fatal("ForgetSession left c2/s")
	}
	if v, _ := c.Get("c1", "s2"); v != 3 {
		t.Fatalf("c1/s2 = %d", v)
	}
	c.Forget("c1")
	if _, ok := c.Get("c1", "s2"); ok {
		t.Fatal("Forget left c1/s2")
	}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 1000 {
				c.Advance("c", "s", uint64(j*8+i))
			}
		}()
	}
	wg.Wait()
	if v, _ := c.Get("c", "s"); v != 999*8+7 {
		t.Fatalf("concurrent max = %d", v)
	}
}
