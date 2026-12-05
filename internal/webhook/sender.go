package webhook

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	mrand "math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"
)

// Defaults for Options.
const (
	DefaultTimeout          = 10 * time.Second
	DefaultMaxAttempts      = 8
	DefaultQueueSize        = 1000
	DefaultBaseBackoff      = time.Second
	DefaultMaxBackoff       = 5 * time.Minute
	DefaultMaxResponseBytes = 64 << 10
)

// Outcomes counted per delivery attempt or per event.
const (
	OutcomeOK        = "ok"        // delivered (2xx)
	OutcomeRetry     = "retry"     // an attempt failed and another one is scheduled
	OutcomeFailed    = "failed"    // given up: a permanent refusal or the last attempt failed
	OutcomeDropped   = "dropped"   // never queued: the endpoint's queue was full, or the bus dropped it
	OutcomeAbandoned = "abandoned" // still queued or waiting for a retry when the service stopped
)

// Source is the event bus (*events.Broker).
type Source interface {
	Subscribe(f events.Filter, buf int) events.Subscription
	ReadSince(f events.Filter, since uint64, limit int) (evs []events.Event, next uint64, gap *events.Gap)
}

// Options configure a Sender.
type Options struct {
	// Endpoints are the validated endpoints (see Specs).
	Endpoints []EndpointSpec
	// Secret returns an endpoint's signing secret (Keys.Secret). Required.
	Secret func(endpointID string) ([]byte, error)
	// Bus is where events come from. Required.
	Bus Source
	// Mask hides secret values in a body just before it is sent. Nil leaves it as the bus has it
	// (already masked when it was stored).
	Mask func([]byte) []byte
	// Version goes into the User-Agent header.
	Version string

	// Timeout bounds one attempt, connecting and reading the answer included.
	Timeout time.Duration
	// MaxAttempts is how many times one event is tried before it is given up.
	MaxAttempts int
	// QueueSize bounds the events waiting per endpoint; more are dropped and counted.
	QueueSize int
	// BaseBackoff and MaxBackoff shape the wait before retry n: min(Base*2^(n-1), Max), ±20%.
	BaseBackoff, MaxBackoff time.Duration
	// MaxResponseBytes bounds how much of an answer is read (and discarded).
	MaxResponseBytes int64

	// Transport replaces the HTTP transport (tests).
	Transport http.RoundTripper
	// After replaces time.After for retry waits (tests: a fake clock).
	After func(time.Duration) <-chan time.Time
	// Now replaces time.Now for signatures.
	Now func() time.Time
	// Jitter returns a number in [0, 1) that spreads retry waits; nil means random.
	Jitter func() float64
	// Logger receives one line per given-up delivery; never URLs beyond their host, bodies or
	// secrets.
	Logger *slog.Logger
}

// Sender delivers events to the endpoints. Start it once; Close it to stop.
type Sender struct {
	o      Options
	eps    []*endpoint
	byType map[string][]*endpoint
	filter events.Filter
	run    string
	client *http.Client
	log    *slog.Logger

	// ctx is the parent of every attempt; cancelled when Close gives up waiting.
	ctx    context.Context
	cancel context.CancelFunc

	stop         chan struct{} // closed by Close: the dispatcher stops reading the bus
	dispatchDone chan struct{}
	drain        chan struct{} // closed once no more events come: retry waits end early
	draining     atomic.Bool
	wg           sync.WaitGroup
	startOnce    sync.Once
	closeOnce    sync.Once
	started      atomic.Bool

	total counters
	// busGap counts events of any type that left the bus's history before a lagging
	// subscription could read them back (an upper bound for the types endpoints want).
	busGap atomic.Uint64
}

type counters struct {
	ok, retry, failed, dropped, abandoned atomic.Uint64
}

func (c *counters) add(outcome string) {
	switch outcome {
	case OutcomeOK:
		c.ok.Add(1)
	case OutcomeRetry:
		c.retry.Add(1)
	case OutcomeFailed:
		c.failed.Add(1)
	case OutcomeDropped:
		c.dropped.Add(1)
	case OutcomeAbandoned:
		c.abandoned.Add(1)
	}
}

type endpoint struct {
	id     string
	url    string
	masked string
	events []string
	q      chan *delivery

	n counters

	mu          sync.Mutex
	lastStatus  int
	lastError   string
	lastAttempt time.Time
}

type delivery struct {
	typ  string
	evID string
	id   string
	body []byte
}

// New checks the options and returns a Sender that has not started.
func New(o Options) (*Sender, error) {
	if o.Bus == nil || o.Secret == nil {
		return nil, errors.New("webhook: a bus and a secret source are required")
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = DefaultMaxAttempts
	}
	if o.QueueSize <= 0 {
		o.QueueSize = DefaultQueueSize
	}
	if o.BaseBackoff <= 0 {
		o.BaseBackoff = DefaultBaseBackoff
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = DefaultMaxBackoff
	}
	if o.MaxBackoff < o.BaseBackoff {
		o.MaxBackoff = o.BaseBackoff
	}
	if o.MaxResponseBytes <= 0 {
		o.MaxResponseBytes = DefaultMaxResponseBytes
	}
	if o.After == nil {
		o.After = time.After
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Jitter == nil {
		o.Jitter = mrand.Float64
	}
	if o.Mask == nil {
		o.Mask = func(b []byte) []byte { return b }
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	tr := o.Transport
	if tr == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.MaxResponseHeaderBytes = 64 << 10
		t.MaxIdleConnsPerHost = 2
		tr = t
	}
	s := &Sender{
		o:      o,
		byType: map[string][]*endpoint{},
		run:    randomHex(4),
		log:    o.Logger,
		client: &http.Client{
			Transport: tr,
			// Redirects are never followed: a 3xx answer is a failed delivery.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		stop:         make(chan struct{}),
		dispatchDone: make(chan struct{}),
		drain:        make(chan struct{}),
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	types := map[string]bool{}
	for _, sp := range o.Endpoints {
		if err := ValidateURL(sp.URL, true); err != nil {
			s.cancel()
			return nil, fmt.Errorf("webhook: %w", err)
		}
		ep := &endpoint{id: EndpointID(sp.URL), url: sp.URL, masked: MaskURL(sp.URL), events: sp.Events,
			q: make(chan *delivery, o.QueueSize)}
		s.eps = append(s.eps, ep)
		for _, t := range sp.Events {
			s.byType[t] = append(s.byType[t], ep)
			types[t] = true
		}
	}
	for t := range types {
		s.filter.Types = append(s.filter.Types, t)
	}
	s.filter.Session = events.AllSessions
	// Private stays false: what a person did under a private pause is never sent.
	if len(s.filter.Types) == 0 {
		// No endpoint wants anything: a filter that matches nothing deliverable.
		s.filter.Types = []string{TestEventType}
	}
	return s, nil
}

// Start subscribes to the bus and starts the workers. Events published after Start returns are
// delivered. It does nothing the second time, or after Close.
func (s *Sender) Start() {
	s.startOnce.Do(func() {
		select {
		case <-s.stop:
			close(s.dispatchDone)
			return
		default:
		}
		s.started.Store(true)
		sub := s.o.Bus.Subscribe(s.filter, 4096)
		for _, ep := range s.eps {
			s.wg.Add(1)
			go s.work(ep)
		}
		go s.dispatch(sub)
	})
}

// dispatch moves events from the bus into the endpoints' queues. It never blocks on an endpoint.
func (s *Sender) dispatch(sub events.Subscription) {
	defer close(s.dispatchDone)
	for {
		select {
		case <-s.stop:
			// What the bus already handed over is queued (or counted as dropped), so the
			// events published while the service stops still go out during the drain.
			s.drainSub(sub)
			sub.Close()
			return
		case e, ok := <-sub.C():
			if ok {
				s.enqueue(e)
				continue
			}
			var le *events.LaggedError
			if !errors.As(sub.Err(), &le) {
				return // the bus closed
			}
			sub = s.catchUp(le.Next)
		}
	}
}

// drainSub enqueues what a subscription already holds, without waiting for more.
func (s *Sender) drainSub(sub events.Subscription) {
	for {
		select {
		case e, ok := <-sub.C():
			if !ok {
				return
			}
			s.enqueue(e)
		default:
			return
		}
	}
}

// catchUp resubscribes after the bus dropped a slow subscription and reads what was missed from
// the bus's history, so nothing is skipped that is still retained.
func (s *Sender) catchUp(from uint64) events.Subscription {
	sub := s.o.Bus.Subscribe(s.filter, 4096)
	start := sub.Start()
	cursor := from
	for cursor < start {
		evs, next, gap := s.o.Bus.ReadSince(s.filter, cursor, events.MaxReadLimit)
		if gap != nil {
			// The bus counts its losses before type filtering: they are reported on their
			// own, not as dropped deliveries.
			s.busGap.Add(gap.Dropped)
		}
		for _, e := range evs {
			if e.Seq > start {
				break
			}
			s.enqueue(e)
		}
		if next <= cursor {
			break
		}
		cursor = next
	}
	return sub
}

func (s *Sender) enqueue(e events.Event) {
	eps := s.byType[e.Type]
	if e.Private || len(eps) == 0 {
		return
	}
	d, err := s.newDelivery(e)
	if err != nil {
		return
	}
	for _, ep := range eps {
		select {
		case ep.q <- d:
		default:
			ep.n.add(OutcomeDropped)
			s.total.add(OutcomeDropped)
		}
	}
}

func (s *Sender) newDelivery(e events.Event) (*delivery, error) {
	e.Private = false
	body, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	return &delivery{typ: e.Type, evID: s.run + "-" + strconv.FormatUint(e.Seq, 10), id: randomHex(16),
		body: s.o.Mask(body)}, nil
}

// work sends an endpoint's queue in order until the queue is closed and empty.
func (s *Sender) work(ep *endpoint) {
	defer s.wg.Done()
	for d := range ep.q {
		s.deliver(ep, d)
	}
}

// deliver tries one event until it is delivered, refused for good, out of attempts, or the
// service stops.
func (s *Sender) deliver(ep *endpoint, d *delivery) {
	finish := func(outcome string) {
		ep.n.add(outcome)
		s.total.add(outcome)
	}
	for attempt := 1; ; attempt++ {
		if s.ctx.Err() != nil {
			finish(OutcomeAbandoned)
			return
		}
		r := s.attempt(s.ctx, ep, d, attempt)
		switch {
		case r.ok:
			finish(OutcomeOK)
			return
		case s.ctx.Err() != nil:
			finish(OutcomeAbandoned)
			return
		case !r.retry || attempt >= s.o.MaxAttempts:
			finish(OutcomeFailed)
			s.log.Warn("a webhook delivery was given up", "endpoint", ep.id, "host", ep.masked, "event", d.typ,
				"attempts", attempt, "status", r.status, "err", r.err)
			return
		case s.draining.Load():
			// The service is stopping: no more waiting for this one.
			finish(OutcomeAbandoned)
			return
		}
		ep.n.add(OutcomeRetry)
		s.total.add(OutcomeRetry)
		wait := s.backoff(attempt)
		if r.retryAfter > 0 {
			wait = min(r.retryAfter, s.o.MaxBackoff)
		}
		select {
		case <-s.o.After(wait):
		case <-s.drain:
			// One last try right away, then the loop above gives up on failure.
		case <-s.ctx.Done():
		}
	}
}

// backoff is the wait after failed attempt n (from 1).
func (s *Sender) backoff(n int) time.Duration {
	d := float64(s.o.BaseBackoff) * math.Pow(2, float64(n-1))
	d = min(d, float64(s.o.MaxBackoff))
	return time.Duration(d * (0.8 + 0.4*s.o.Jitter()))
}

type result struct {
	ok         bool
	retry      bool
	status     int
	retryAfter time.Duration
	err        string
}

// attempt sends one request and classifies the answer.
func (s *Sender) attempt(parent context.Context, ep *endpoint, d *delivery, n int) (r result) {
	defer func() {
		ep.mu.Lock()
		ep.lastStatus, ep.lastError, ep.lastAttempt = r.status, r.err, s.o.Now()
		ep.mu.Unlock()
	}()
	secret, err := s.o.Secret(ep.id)
	if err != nil {
		return result{err: "no signing key: " + err.Error()}
	}
	ctx, cancel := context.WithTimeout(parent, s.o.Timeout)
	defer cancel()
	// Masked again on every send: the masker may have learned a value while this waited.
	body := s.o.Mask(d.body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.url, bytes.NewReader(body))
	if err != nil {
		return result{err: "the request could not be built"}
	}
	h := req.Header
	h.Set("Content-Type", "application/json")
	h.Set("User-Agent", "reya-browser/"+s.o.Version)
	h.Set(HeaderEventType, d.typ)
	h.Set(HeaderEventID, d.evID)
	h.Set(HeaderDelivery, d.id)
	h.Set(HeaderAttempt, strconv.Itoa(n))
	h.Set(HeaderEndpoint, ep.id)
	h.Set(HeaderSignature, Sign(secret, s.o.Now(), body))
	res, err := s.client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && parent.Err() == nil {
			return result{retry: true, err: fmt.Sprintf("no answer within %s", s.o.Timeout)}
		}
		return result{retry: true, err: cleanError(err)}
	}
	// Read a bounded part of the answer so the connection can be reused; the rest is dropped
	// with the connection.
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, s.o.MaxResponseBytes))
	_ = res.Body.Close()
	r = result{status: res.StatusCode}
	switch c := res.StatusCode; {
	case c >= 200 && c < 300:
		r.ok = true
	case c >= 300 && c < 400:
		r.err = "the endpoint answered with a redirect, which is not followed"
	case c == http.StatusRequestTimeout || c == http.StatusTooEarly || c == http.StatusTooManyRequests || c >= 500:
		r.retry = true
		r.err = "the endpoint answered " + strconv.Itoa(c)
		r.retryAfter = retryAfter(res.Header.Get("Retry-After"), s.o.Now())
	default:
		r.err = "the endpoint refused the delivery with " + strconv.Itoa(c)
	}
	return r
}

// cleanError drops the URL a transport error quotes (its path or query may hold a token).
func cleanError(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		err = ue.Err
	}
	msg := err.Error()
	if len(msg) > 200 {
		msg = msg[:200] + "…"
	}
	return msg
}

// retryAfter parses a Retry-After header: seconds or an HTTP date.
func retryAfter(v string, now time.Time) time.Duration {
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(min(n, 86400)) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

// Close stops reading the bus, lets the workers send what is queued (failures are not retried
// any more) until ctx ends, then cancels what is still in flight and counts the rest as
// abandoned. It returns when every worker has stopped.
func (s *Sender) Close(ctx context.Context) {
	s.closeOnce.Do(func() {
		close(s.stop)
		s.startOnce.Do(func() { close(s.dispatchDone) }) // never started: nothing to wait for
		<-s.dispatchDone
		s.draining.Store(true)
		close(s.drain)
		for _, ep := range s.eps {
			close(ep.q)
		}
		if !s.started.Load() {
			for _, ep := range s.eps {
				for range ep.q {
					ep.n.add(OutcomeAbandoned)
					s.total.add(OutcomeAbandoned)
				}
			}
		}
		done := make(chan struct{})
		go func() {
			s.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-ctx.Done():
			s.cancel()
			<-done
		}
		s.cancel()
	})
}

// Stats are the totals over every endpoint.
type Stats struct {
	Endpoints int
	// Delivered, Retries, Failed, Dropped and Abandoned count the outcomes (see Outcome*).
	Delivered, Retries, Failed, Dropped, Abandoned uint64
	// BusGap counts events of any type the bus no longer held when a lagging subscription
	// caught up; some may not have been for any endpoint.
	BusGap uint64
	// Queued is how many events wait now.
	Queued int
}

// Stats returns the totals.
func (s *Sender) Stats() Stats {
	st := Stats{Endpoints: len(s.eps), Delivered: s.total.ok.Load(), Retries: s.total.retry.Load(),
		Failed: s.total.failed.Load(), Dropped: s.total.dropped.Load(), Abandoned: s.total.abandoned.Load(),
		BusGap: s.busGap.Load()}
	for _, ep := range s.eps {
		st.Queued += len(ep.q)
	}
	return st
}

// EndpointInfo describes an endpoint for the operator. It never holds the URL beyond its scheme
// and host, nor the signing secret.
type EndpointInfo struct {
	ID          string     `json:"id"`
	URL         string     `json:"url"`
	Events      []string   `json:"events"`
	Delivered   uint64     `json:"delivered"`
	Retries     uint64     `json:"retries"`
	Failed      uint64     `json:"failed"`
	Dropped     uint64     `json:"dropped"`
	Abandoned   uint64     `json:"abandoned"`
	Queued      int        `json:"queued"`
	LastStatus  int        `json:"last_status,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	LastAttempt *time.Time `json:"last_attempt,omitempty"`
}

// Endpoints describes every endpoint.
func (s *Sender) Endpoints() []EndpointInfo {
	out := make([]EndpointInfo, 0, len(s.eps))
	for _, ep := range s.eps {
		i := EndpointInfo{ID: ep.id, URL: ep.masked, Events: append([]string(nil), ep.events...),
			Delivered: ep.n.ok.Load(), Retries: ep.n.retry.Load(), Failed: ep.n.failed.Load(),
			Dropped: ep.n.dropped.Load(), Abandoned: ep.n.abandoned.Load(), Queued: len(ep.q)}
		ep.mu.Lock()
		i.LastStatus, i.LastError = ep.lastStatus, ep.lastError
		if !ep.lastAttempt.IsZero() {
			t := ep.lastAttempt
			i.LastAttempt = &t
		}
		ep.mu.Unlock()
		out = append(out, i)
	}
	return out
}

// TestResult is the outcome of a test delivery.
type TestResult struct {
	Endpoint string `json:"endpoint"`
	OK       bool   `json:"ok"`
	Status   int    `json:"status,omitempty"`
	Error    string `json:"error,omitempty"`
	MS       int64  `json:"ms"`
}

// ErrUnknownEndpoint is returned by Test for an id no endpoint has.
var ErrUnknownEndpoint = errors.New("webhook: no endpoint has this id")

// Test sends one signed webhook.test event to an endpoint, once, without retries, outside its
// queue, and reports the answer.
func (s *Sender) Test(ctx context.Context, id string) (TestResult, error) {
	var ep *endpoint
	for _, e := range s.eps {
		if e.id == id {
			ep = e
		}
	}
	if ep == nil {
		return TestResult{}, ErrUnknownEndpoint
	}
	data, _ := json.Marshal(map[string]string{"endpoint": ep.id})
	d, err := s.newDelivery(events.Event{Type: TestEventType, TS: s.o.Now().UTC(), Data: data})
	if err != nil {
		return TestResult{}, err
	}
	start := time.Now()
	r := s.attempt(ctx, ep, d, 1)
	return TestResult{Endpoint: ep.id, OK: r.ok, Status: r.status, Error: r.err, MS: time.Since(start).Milliseconds()}, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
