package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/vault"
	"github.com/sahilparekh/reya-browser/internal/webhook"
)

func telemetryDirs(t *testing.T) config.Dirs {
	t.Helper()
	root := t.TempDir()
	dirs := config.Dirs{Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config"),
		Cache: filepath.Join(root, "cache"), Run: filepath.Join(root, "run"), Logs: filepath.Join(root, "logs")}
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	return dirs
}

func TestServiceWebhooksAndMetrics(t *testing.T) {
	const canary = "Canary-Webhook-Value-99317"
	var mu sync.Mutex
	var bodies [][]byte
	var sigs []string
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, b)
		sigs = append(sigs, r.Header.Get(webhook.HeaderSignature))
		mu.Unlock()
	}))
	defer recv.Close()

	dirs := telemetryDirs(t)
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off"
	cfg.Webhooks.URLs = []string{recv.URL + "/hook?token=abc"}
	cfg.Webhooks.Events = []string{"session.*", "stealth.wall"}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	v := scratchVault(t)
	domains := []string{"app.test"}
	if _, err := v.Put(vault.PutRequest{Name: "APP_PW", Value: []byte(canary), Scope: vault.ScopeUpdate{Domains: &domains}, Actor: vault.ActorCLI}); err != nil {
		t.Fatal(err)
	}
	logs := &syncLogBuf{}
	svc, err := New(context.Background(), Options{Config: cfg, Dirs: dirs, Version: "test", Vault: v,
		Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			svc.Close(context.Background())
		}
	})

	pub := func(session, typ string, data map[string]any) {
		raw, _ := json.Marshal(data)
		svc.Bus().Publish(events.Event{Session: session, Type: typ, Data: raw})
	}
	pub("s1", "session.ready", map[string]any{"name": "alpha", "note": "typed " + canary})
	pub("s1", "stealth.wall", map[string]any{"kind": "captcha", "url": "https://app.test/"})
	pub("s1", "stealth.wall", map[string]any{"kind": "https://evil.test/very-long-agent-chosen-value"})
	pub("s1", "network.response", map[string]any{"url": "https://app.test/"})
	pub("s1", "session.closed", map[string]any{"name": "alpha", "reason": "idle"})
	pub("s1", "session.closed", map[string]any{"name": "alpha", "reason": "agent wrote this " + canary})
	svc.ObserveCall("click", 20*time.Millisecond, "")
	svc.ObserveCall("click", 30*time.Millisecond, "TIMEOUT")
	svc.ObserveCall("open", time.Millisecond, "not a code")

	var text string
	deadline := time.Now().Add(5 * time.Second)
	for {
		var b bytes.Buffer
		if err := svc.WriteMetrics(&b); err != nil {
			t.Fatal(err)
		}
		text = b.String()
		mu.Lock()
		n := len(bodies)
		mu.Unlock()
		if n == 5 && strings.Contains(text, `reya_sessions_closed_total{reason="other"} 1`) && strings.Contains(text, "reya_webhook_deliveries_total{outcome=\"ok\"} 5") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("deliveries %d; metrics:\n%s", n, text)
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, want := range []string{
		`reya_sessions_started_total 1`,
		`reya_sessions_closed_total{reason="idle"} 1`,
		`reya_walls_total{kind="captcha"} 1`,
		`reya_walls_total{kind="other"} 1`,
		`reya_tool_calls_total{tool="click",outcome="ok"} 1`,
		`reya_tool_calls_total{tool="click",outcome="error"} 1`,
		`reya_errors_total{code="TIMEOUT"} 1`,
		`reya_errors_total{code="other"} 1`,
		`reya_webhook_endpoints 1`,
		`reya_sessions{state="ready"} 0`,
		`reya_build_info{version="test",`,
		"# TYPE reya_tool_call_duration_seconds histogram",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics lack %q:\n%s", want, text)
		}
	}
	for _, leak := range []string{canary, "evil.test", "alpha", "abc", "/hook"} {
		if strings.Contains(text, leak) {
			t.Errorf("metrics leak %q", leak)
		}
	}

	keys := webhook.NewKeys(filepath.Join(dirs.Data, webhook.KeyFile))
	secret, err := keys.Secret(webhook.EndpointID(cfg.Webhooks.URLs[0]))
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	for i, b := range bodies {
		if bytes.Contains(b, []byte(canary)) {
			t.Errorf("delivery %d carries the secret: %s", i, b)
		}
		if err := webhook.Verify(secret, sigs[i], b, time.Now(), 0); err != nil {
			t.Errorf("delivery %d: %v", i, err)
		}
	}
	if !bytes.Contains(bodies[0], []byte("[secret:APP_PW]")) {
		t.Errorf("first delivery not masked: %s", bodies[0])
	}
	mu.Unlock()
	if info := svc.Webhooks(); len(info) != 1 || strings.Contains(info[0].URL, "abc") || info[0].Delivered != 5 {
		t.Errorf("webhooks %+v", info)
	}
	if strings.Contains(logs.String(), string(secret)) || strings.Contains(logs.String(), "token=abc") {
		t.Errorf("logs leak: %s", logs.String())
	}

	// Close delivers what a stopping service publishes on its way down.
	pub("s2", "session.closed", map[string]any{"name": "beta", "reason": "daemon_stop"})
	svc.Close(context.Background())
	closed = true
	mu.Lock()
	n := len(bodies)
	mu.Unlock()
	if n != 6 {
		t.Errorf("%d deliveries after close, want 6", n)
	}
}

func TestServiceRefusesBadWebhookConfig(t *testing.T) {
	dirs := telemetryDirs(t)
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off"
	cfg.Webhooks.URLs = []string{"http://hooks.example.com/path?token=SECRETTOKEN"}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	_, err := New(context.Background(), Options{Config: cfg, Dirs: dirs, NoVault: true})
	if err == nil || !strings.Contains(err.Error(), "webhooks.urls[0]") || strings.Contains(err.Error(), "SECRETTOKEN") {
		t.Fatalf("New = %v", err)
	}
	cfg.Webhooks.Events = []string{"network.*"}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "webhooks.events") {
		t.Errorf("Validate = %v", err)
	}
}

func TestServiceWithoutWebhooks(t *testing.T) {
	dirs := telemetryDirs(t)
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off"
	svc, err := New(context.Background(), Options{Config: cfg, Dirs: dirs, NoVault: true})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close(context.Background())
	if len(svc.Webhooks()) != 0 {
		t.Error("endpoints without configuration")
	}
	if _, err := svc.TestWebhook(context.Background(), "wh_x"); err == nil {
		t.Error("test delivery without endpoints")
	}
	var b bytes.Buffer
	_ = svc.WriteMetrics(&b)
	if !strings.Contains(b.String(), "reya_webhook_endpoints 0") {
		t.Errorf("metrics:\n%s", b.String())
	}
}

// After the bus drops the counters' subscription, the counts are made up from the bus's history
// rather than restarted from now; nothing still in the history is reported as missed.
func TestServiceMetricsCatchUpFromHistory(t *testing.T) {
	dirs := telemetryDirs(t)
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off"
	svc, err := New(context.Background(), Options{Config: cfg, Dirs: dirs, NoVault: true})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close(context.Background())
	from := svc.Bus().Head()
	for range 3 {
		svc.Bus().Publish(events.Event{Session: "s", Type: "session.ready", Data: json.RawMessage(`{}`)})
	}
	svc.Bus().Publish(events.Event{Session: "s", Type: "network.request", Data: json.RawMessage(`{}`)})
	metric := func() string {
		var b bytes.Buffer
		_ = svc.WriteMetrics(&b)
		return b.String()
	}
	waitText := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(metric(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("metrics lack %q:\n%s", want, metric())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitText("reya_sessions_started_total 3\n")
	// Replaying the same stretch, as a catch-up after a lag does, counts it from history.
	sub := svc.catchUpCounts(from)
	sub.Close()
	waitText("reya_sessions_started_total 6\n")
	if !strings.Contains(metric(), "reya_metrics_events_missed_total 0\n") {
		t.Errorf("events still in the history counted as missed:\n%s", metric())
	}
}
