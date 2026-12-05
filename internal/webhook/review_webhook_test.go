package webhook

import (
	"bytes"
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"
)

// gateSource is a bus whose subscription hands out its channel only once the test releases it,
// so the dispatcher can be made to see "stop" and "events waiting" at the same moment.
type gateSource struct {
	ch      chan events.Event
	release chan struct{}
}

type gateSub struct{ src *gateSource }

func (s gateSub) C() <-chan events.Event { <-s.src.release; return s.src.ch }
func (gateSub) Err() error               { return events.ErrClosed }
func (gateSub) Close()                   {}
func (gateSub) Start() uint64            { return 0 }

func (g *gateSource) Subscribe(events.Filter, int) events.Subscription { return gateSub{g} }
func (g *gateSource) ReadSince(_ events.Filter, since uint64, _ int) ([]events.Event, uint64, *events.Gap) {
	return nil, since, nil
}

// Close stops the dispatcher without draining what the bus already handed to its subscription:
// events sitting in the subscription's buffer are neither delivered nor counted (not even as
// abandoned), so the per-outcome counters no longer add up to what was published.
func TestReviewCloseLosesBufferedEvents(t *testing.T) {
	rc := newReceiver(t)
	keys := NewKeys(filepath.Join(t.TempDir(), KeyFile))
	if err := keys.Ensure(); err != nil {
		t.Fatal(err)
	}
	specs, err := Specs([]string{rc.srv.URL}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	const n = 20
	src := &gateSource{ch: make(chan events.Event, n), release: make(chan struct{})}
	s, err := New(Options{Endpoints: specs, Secret: keys.Secret, Bus: src})
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	done := make(chan struct{})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.Close(ctx)
		close(done)
	}()
	<-s.stop // Close has begun
	for i := range n {
		src.ch <- events.Event{Seq: uint64(i + 1), Session: "s", Type: "session.ready"}
	}
	close(src.release)
	<-done
	st := s.Stats()
	if got := st.Delivered + st.Failed + st.Dropped + st.Abandoned; got != n {
		t.Errorf("%d events were handed to the sender before Close; only %d are delivered or counted (%+v): the rest vanished uncounted", n, got, st)
	}
}

// Options.Mask and the package doc promise a body is masked "just before it is sent", but the
// mask runs once, when the event is queued. A value that becomes a secret while the delivery
// waits for a retry (retries span up to hours) still goes out in the clear.
func TestReviewMaskNotAppliedAtSend(t *testing.T) {
	rc := newReceiver(t)
	rc.script = []int{503}
	var secret atomic.Value
	secret.Store("")
	fire := make(chan time.Time, 1)
	h := newHarness(t, []string{rc.srv.URL}, func(o *Options) {
		o.Mask = func(b []byte) []byte {
			if v := secret.Load().(string); v != "" {
				return bytes.ReplaceAll(b, []byte(v), []byte("[secret]"))
			}
			return b
		}
		o.After = func(time.Duration) <-chan time.Time { return fire }
	})
	h.publish("s", "session.ready", map[string]string{"note": "hunter2-value"})
	rc.wait(1)
	secret.Store("hunter2-value") // the masker learns the value before the retry is sent
	fire <- time.Time{}
	rc.wait(2)
	if body := rc.all()[1].body; bytes.Contains(body, []byte("hunter2-value")) {
		t.Errorf("the retry went out with a value the masker now knows: %s", body)
	}
}

// catchUp adds Gap.Dropped to the "dropped" outcome, but the bus counts that figure before type
// filtering: high-volume events no endpoint subscribed to (network, console) inflate
// reya_webhook_deliveries_total{outcome="dropped"} after any lag.
func TestReviewCatchUpCountsUnrelatedGapAsDropped(t *testing.T) {
	rc := newReceiver(t)
	bus := events.New(events.Config{MaxEvents: 8})
	defer bus.Close()
	keys := NewKeys(filepath.Join(t.TempDir(), KeyFile))
	if err := keys.Ensure(); err != nil {
		t.Fatal(err)
	}
	specs, _ := Specs([]string{rc.srv.URL}, nil, false)
	s, err := New(Options{Endpoints: specs, Secret: keys.Secret, Bus: bus, QueueSize: 1000})
	if err != nil {
		t.Fatal(err)
	}
	sub := bus.Subscribe(s.filter, 1)
	bus.Publish(events.Event{Session: "s", Type: "session.ready"}) // fills the buffer
	bus.Publish(events.Event{Session: "s", Type: "session.ready"}) // lags the subscription: the only matching loss
	for range 50 {
		bus.Publish(events.Event{Session: "s", Type: "network.request"}) // evicts it, and are not wanted anyway
	}
	s.started.Store(true)
	s.startOnce.Do(func() {})
	var wg sync.WaitGroup
	for _, ep := range s.eps {
		s.wg.Add(1)
		go s.work(ep)
	}
	wg.Add(1)
	go func() { defer wg.Done(); s.dispatch(sub) }()
	waitFor(t, "the first event", func() bool { return s.Stats().Delivered >= 1 })
	bus.Publish(events.Event{Session: "s", Type: "session.ready"}) // after the catch-up
	waitFor(t, "the event after the catch-up", func() bool { return s.Stats().Delivered >= 2 })
	s.Close(context.Background())
	wg.Wait()
	if d := s.Stats().Dropped; d > 1 {
		t.Errorf("dropped = %d, but only one event any endpoint wanted was lost", d)
	}
}

// ValidateURL accepts an https URL with no host name ("https://:8443/hook"): u.Host is ":8443",
// so the check passes, the service starts, and every delivery to it fails for ever.
func TestReviewValidateURLEmptyHost(t *testing.T) {
	for _, u := range []string{"https://:8443/hook", "https://user@:443/hook"} {
		if err := ValidateURL(u, false); err == nil {
			t.Errorf("ValidateURL(%q) = nil; a URL without a host name must be refused", u)
		}
	}
}
