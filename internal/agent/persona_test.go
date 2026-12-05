package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/testsite"
)

// A profile whose persona cannot be loaded refuses the session with a clear error and hint while
// personas are on; with personas off the persona is not read. No browser is needed: the start
// stops before the launch, or at the launch of a missing binary.
func TestPersonaThatCannotLoadRefusesSession(t *testing.T) {
	for _, identity := range []bool{true, false} {
		svc, a, logs := reviewService(t, func(o *runtime.Options) {
			o.Config.Stealth.Identity = identity
			o.Resolve = func(context.Context, string) (browser.Binary, error) {
				return browser.Binary{Engine: browser.EngineChrome, Path: filepath.Join(t.TempDir(), "no-such-chrome"), Version: "131.0.6778.85"}, nil
			}
		})
		reg, err := a.Registry()
		if err != nil {
			t.Fatal(err)
		}
		r := &rig{t: t, a: a, svc: svc, reg: reg, logs: logs, ctx: WithCaller(context.Background(), session.Caller{Owner: "review:" + t.Name()})}
		r.must("profile", `{"action":"create","name":"broken"}`)
		if err := os.WriteFile(filepath.Join(svc.Dirs().Data, "profiles", "broken", "persona.json"), []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		text, res := r.call("session", `{"action":"create","name":"b1","profile":"broken"}`)
		if !res.IsError() {
			t.Fatalf("a session started without a browser:\n%s", text)
		}
		isPersona := strings.HasPrefix(string(res.Error.Code), "PERSONA_")
		if identity && (!isPersona || !strings.Contains(res.Error.Message, "persona could not be loaded") || !strings.Contains(res.Error.Hint, "stealth.identity")) {
			t.Errorf("personas on: %s", text)
		}
		if !identity && isPersona {
			t.Errorf("personas off, yet the persona was read: %s", text)
		}
	}
}

// A headless Edge (here a Chrome binary reported as Edge, which discovery gives only its own
// version for) starts with personas on: the reduced User-Agent string of its version, without
// the headless marker, and its own client hints, with a notice that says so.
func TestPersonaEdgeStartsWithItsOwnClientHints(t *testing.T) {
	r := stealthRig(t, func(o *runtime.Options, _ *testsite.Site) {
		path := o.Launch.Path
		v, _, _, err := browser.ProbeVersion(context.Background(), path)
		if err != nil {
			t.Skipf("the test browser's version cannot be read: %v", err)
		}
		o.Resolve = func(context.Context, string) (browser.Binary, error) {
			return browser.Binary{Engine: browser.EngineChrome, Path: path, Version: v, Channel: browser.ChannelEdge}, nil
		}
	})
	r.must("session", `{"action":"create","name":"ed"}`)
	text := r.must("open", `{"url":"https://app.test/stealth/blank","session":"ed"}`)
	if !strings.Contains(text, "own client hints") {
		t.Errorf("no notice about the client hints: %s", text)
	}
	ua := r.str("ed", "navigator.userAgent")
	brands := r.str("ed", "JSON.stringify(navigator.userAgentData.brands)")
	if !strings.Contains(ua, " Edg/") || strings.Contains(strings.ToLower(ua+brands), "headless") {
		t.Fatalf("the page sees %s %s", ua, brands)
	}
}
