package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/metrics"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/supervisor"
	"github.com/sahilparekh/reya-browser/internal/tabs"
	"github.com/sahilparekh/reya-browser/internal/webhook"
)

// webhookDrain bounds how long a stopping service keeps sending queued webhook deliveries.
const webhookDrain = 5 * time.Second

// telemetry is the service's metrics registry and webhook sender.
type telemetry struct {
	reg   *metrics.Registry
	specs []webhook.EndpointSpec
	keys  *webhook.Keys   // nil without endpoints
	hooks *webhook.Sender // nil without endpoints
	stop  chan struct{}   // closed by stopTelemetry
	done  chan struct{}   // closed when countEvents returns
	start time.Time

	calls    *metrics.Counter
	callTime *metrics.Histogram
	errs     *metrics.Counter
	lost     *metrics.Counter
	byType   map[string]func(events.Event)
}

// newTelemetry checks the webhook settings and prepares the signing key. It starts nothing.
func newTelemetry(o Options) (*telemetry, error) {
	t := &telemetry{reg: metrics.NewRegistry(), start: time.Now(), byType: map[string]func(events.Event){}}
	w := o.Config.Webhooks
	if len(w.URLs) == 0 {
		return t, nil
	}
	specs, err := webhook.Specs(w.URLs, w.Events, w.AllowHTTP)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(o.Dirs.Data, 0o700); err != nil {
		return nil, fmt.Errorf("webhooks: %w", err)
	}
	t.keys = webhook.NewKeys(filepath.Join(o.Dirs.Data, webhook.KeyFile))
	if err := t.keys.Ensure(); err != nil {
		return nil, err
	}
	t.specs = specs
	return t, nil
}

// startTelemetry registers the metric families and starts the event consumers.
func (s *Service) startTelemetry() {
	t := s.tel
	if len(t.specs) > 0 {
		w := s.cfg.Webhooks
		h, err := webhook.New(webhook.Options{
			Endpoints: t.specs, Secret: t.keys.Secret, Bus: s.bus, Mask: s.MaskBytes, Version: s.o.Version,
			Timeout: w.Timeout.Std(), MaxAttempts: w.MaxAttempts, QueueSize: w.QueueSize, Logger: s.log,
		})
		if err != nil {
			s.log.Error("webhooks are off: the sender could not start", "err", err)
		} else {
			t.hooks = h
			h.Start()
		}
	}
	s.registerMetrics()
	sub := s.bus.Subscribe(t.filter(), 4096)
	t.stop, t.done = make(chan struct{}), make(chan struct{})
	go s.countEvents(sub)
}

// stopTelemetry stops the event consumers; queued webhook deliveries get a short grace.
func (s *Service) stopTelemetry(ctx context.Context) {
	t := s.tel
	if t == nil || t.done == nil {
		return
	}
	if t.hooks != nil {
		dctx, cancel := context.WithTimeout(ctx, webhookDrain)
		t.hooks.Close(dctx)
		cancel()
	}
	close(t.stop)
	<-t.done
}

func (t *telemetry) types() []string {
	out := make([]string, 0, len(t.byType))
	for typ := range t.byType {
		out = append(out, typ)
	}
	return out
}

// filter selects the events the counters use, private ones included: only their counts leave.
func (t *telemetry) filter() events.Filter {
	return events.Filter{Session: events.AllSessions, Types: t.types(), Private: true, Stale: true}
}

// countEvents feeds the event counters from the bus. Counts only: no payload leaves here.
func (s *Service) countEvents(sub events.Subscription) {
	t := s.tel
	defer close(t.done)
	defer func() { sub.Close() }()
	for {
		select {
		case <-t.stop:
			return
		case e, ok := <-sub.C():
			if ok {
				t.count(e)
				continue
			}
			var le *events.LaggedError
			if !errors.As(sub.Err(), &le) {
				return // the bus closed
			}
			sub = s.catchUpCounts(le.Next)
		}
	}
}

func (t *telemetry) count(e events.Event) {
	if f := t.byType[e.Type]; f != nil {
		f(e)
	}
}

// catchUpCounts resubscribes after the bus dropped the counters' subscription, and counts what
// was missed from the bus's history first. Only events the history no longer holds are counted
// as missed (the bus counts those before type filtering, so it is an upper bound).
func (s *Service) catchUpCounts(from uint64) events.Subscription {
	t := s.tel
	f := t.filter()
	sub := s.bus.Subscribe(f, 4096)
	start := sub.Start()
	for cursor := from; cursor < start; {
		evs, next, gap := s.bus.ReadSince(f, cursor, events.MaxReadLimit)
		if gap != nil {
			t.lost.Add(float64(gap.Dropped))
		}
		for _, e := range evs {
			if e.Seq > start {
				break
			}
			t.count(e)
		}
		if next <= cursor {
			break
		}
		cursor = next
	}
	return sub
}

// Bounded label values.
var (
	closeReasons = map[string]bool{session.ReasonRequested: true, session.ReasonIdle: true, session.ReasonEvicted: true,
		session.ReasonCrashed: true, session.ReasonOwnerGone: true, session.ReasonStopping: true, session.ReasonKilled: true}
	pauseBy   = map[string]bool{string(session.PauseByAgent): true, string(session.PauseByOperator): true, string(session.PauseByAuto): true}
	wordLabel = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	codeLabel = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,63}$`)
)

func pick(v string, ok bool) string {
	if !ok {
		return metrics.Other
	}
	return v
}

// eventField reads one string field of an event's data.
func eventField(e events.Event, key string) string {
	var m map[string]any
	if json.Unmarshal(e.Data, &m) != nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}

// durationBuckets spans 5 ms to 30 s.
var durationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

func (s *Service) registerMetrics() {
	t, r := s.tel, s.tel.reg

	r.NewGaugeFunc("reya_build_info", "Version of the running binary (always 1).", []string{"version", "goos", "goarch"},
		func(emit func(float64, ...string)) {
			emit(1, s.o.Version, goruntime.GOOS, goruntime.GOARCH)
		})
	r.NewGaugeFunc("reya_start_time_seconds", "When the service started, in Unix seconds.", nil,
		func(emit func(float64, ...string)) { emit(float64(t.start.Unix())) })
	r.NewGaugeFunc("reya_sessions", "Sessions by state.", []string{"state"}, func(emit func(float64, ...string)) {
		counts := map[string]int{string(session.StateStarting): 0, string(session.StateReady): 0, string(session.StateCrashed): 0}
		for _, ss := range s.mgr.Sessions() {
			counts[string(ss.State())]++
		}
		for st, n := range counts {
			emit(float64(n), st)
		}
	})
	r.NewGaugeFunc("reya_sessions_paused", "Sessions paused for a person.", nil, func(emit func(float64, ...string)) {
		n := 0
		for _, ss := range s.mgr.Sessions() {
			if _, ok := ss.Paused(); ok {
				n++
			}
		}
		emit(float64(n))
	})
	r.NewGaugeFunc("reya_session_limit", "The most sessions that may run at once (sessions.max).", nil,
		func(emit func(float64, ...string)) { emit(float64(s.cfg.Sessions.Max)) })
	r.NewGaugeFunc("reya_browser_processes", "Sessions whose browser process runs.", nil, func(emit func(float64, ...string)) {
		n := 0
		for _, ss := range s.mgr.Sessions() {
			if sup := ss.Supervisor(); sup != nil && sup.Info().PID > 0 {
				n++
			}
		}
		emit(float64(n))
	})
	r.NewCounterFunc("reya_events_total", "Events published on the event bus.", nil,
		func(emit func(float64, ...string)) { emit(float64(s.bus.Head())) })

	count := func(name, help, typ string) {
		c := r.NewCounter(name, help)
		t.byType[typ] = func(events.Event) { c.Inc() }
	}
	count("reya_sessions_started_total", "Sessions whose browser became ready.", session.EventReady)
	count("reya_sessions_crashed_total", "Sessions that ended because their browser crashed.", session.EventCrashed)
	count("reya_browser_crashes_total", "Browser crashes.", supervisor.EventCrashed)
	count("reya_browser_restarts_total", "Browsers restarted after a crash.", supervisor.EventRestarted)
	count("reya_tab_crashes_total", "Tabs whose renderer crashed.", tabs.EventTabCrashed)
	count("reya_pauses_expired_total", "Pauses that outlived hitl.max_pause.", session.EventPauseExpired)
	count("reya_secret_requests_total", "Secrets agents asked a person for.", EventSecretRequested)
	count("reya_display_failures_total", "Virtual displays that failed.", "display.failed")

	closed := r.NewCounter("reya_sessions_closed_total", "Sessions closed, by reason.", "reason")
	t.byType[session.EventClosed] = func(e events.Event) {
		v := eventField(e, "reason")
		closed.Inc(pick(v, closeReasons[v]))
	}
	paused := r.NewCounter("reya_pauses_total", "Sessions paused for a person, by who paused them.", "by")
	t.byType[session.EventPaused] = func(e events.Event) {
		v := eventField(e, "by")
		paused.Inc(pick(v, pauseBy[v]))
	}
	walls := r.NewCounter("reya_walls_total", "Pages recognised as a wall a person must clear (CAPTCHA, bot check, sign-in), by kind.", "kind")
	t.byType[EventWall] = func(e events.Event) {
		v := eventField(e, "kind")
		walls.Inc(pick(v, wordLabel.MatchString(v)))
	}
	downloads := r.NewCounter("reya_downloads_total", "Downloads that ended, by outcome.", "outcome")
	t.byType[tabs.EventDownloadDone] = func(events.Event) { downloads.Inc("done") }
	t.byType[tabs.EventDownloadFailed] = func(events.Event) { downloads.Inc("failed") }
	t.lost = r.NewCounter("reya_metrics_events_missed_total",
		"Events that left the bus's history before the metrics consumer could count them (any type: an upper bound).")

	t.calls = r.NewCounter("reya_tool_calls_total", "Tool calls served over the HTTP API, by tool and outcome.", "tool", "outcome")
	t.callTime = r.NewHistogram("reya_tool_call_duration_seconds", "Duration of tool calls served over the HTTP API.", durationBuckets, "tool")
	t.errs = r.NewCounter("reya_errors_total", "Failed tool calls, by error code.", "code")

	webhooks := func() webhook.Stats {
		if t.hooks == nil {
			return webhook.Stats{}
		}
		return t.hooks.Stats()
	}
	r.NewGaugeFunc("reya_webhook_endpoints", "Configured webhook endpoints.", nil,
		func(emit func(float64, ...string)) { emit(float64(webhooks().Endpoints)) })
	r.NewGaugeFunc("reya_webhook_queue_depth", "Webhook deliveries waiting.", nil,
		func(emit func(float64, ...string)) { emit(float64(webhooks().Queued)) })
	r.NewCounterFunc("reya_webhook_deliveries_total",
		"Webhook delivery outcomes: ok, retry (an attempt failed, another follows), failed (given up), dropped (queue full), abandoned (service stopped).",
		[]string{"outcome"}, func(emit func(float64, ...string)) {
			st := webhooks()
			emit(float64(st.Delivered), webhook.OutcomeOK)
			emit(float64(st.Retries), webhook.OutcomeRetry)
			emit(float64(st.Failed), webhook.OutcomeFailed)
			emit(float64(st.Dropped), webhook.OutcomeDropped)
			emit(float64(st.Abandoned), webhook.OutcomeAbandoned)
		})
	r.NewCounterFunc("reya_webhook_events_missed_total",
		"Events of any type the bus no longer held when the webhook sender caught up after falling behind (an upper bound).",
		nil, func(emit func(float64, ...string)) { emit(float64(webhooks().BusGap)) })

	r.NewGaugeFunc("reya_go_goroutines", "Goroutines of the service process.", nil,
		func(emit func(float64, ...string)) { emit(float64(goruntime.NumGoroutine())) })
	r.NewGaugeFunc("reya_go_heap_bytes", "Heap memory in use by the service process.", nil,
		func(emit func(float64, ...string)) {
			var ms goruntime.MemStats
			goruntime.ReadMemStats(&ms)
			emit(float64(ms.HeapInuse))
		})
	s.registerPoolMetrics()
}

// WriteMetrics writes the service's metrics in the Prometheus text format.
func (s *Service) WriteMetrics(w io.Writer) error { return s.tel.reg.WriteText(w) }

// ObserveCall counts one tool call: its tool, how long it took and its error code ("" when it
// succeeded).
func (s *Service) ObserveCall(tool string, d time.Duration, code string) {
	t := s.tel
	if t.calls == nil {
		return
	}
	outcome := "ok"
	if code != "" {
		outcome = "error"
		t.errs.Inc(pick(code, codeLabel.MatchString(code)))
	}
	t.calls.Inc(tool, outcome)
	t.callTime.Observe(d.Seconds(), tool)
}

// Webhooks describes the configured webhook endpoints for the operator: id, scheme and host,
// events and delivery counts. Never the full URL or a signing secret.
func (s *Service) Webhooks() []webhook.EndpointInfo {
	if s.tel.hooks == nil {
		return []webhook.EndpointInfo{}
	}
	return s.tel.hooks.Endpoints()
}

// TestWebhook sends a signed test event to one endpoint and reports the answer.
func (s *Service) TestWebhook(ctx context.Context, id string) (webhook.TestResult, error) {
	if s.tel.hooks == nil {
		return webhook.TestResult{}, webhook.ErrUnknownEndpoint
	}
	return s.tel.hooks.Test(ctx, id)
}
