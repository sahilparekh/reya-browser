package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
)

func check(p *Policy, ctx context.Context, method, params, targetType string) Decision {
	var raw []byte
	if params != "" {
		raw = []byte(params)
	}
	return p.Check(ctx, CallInfo{SessionID: "S1", TargetType: targetType, Method: method, Params: raw})
}

var allModes = []Mode{ModeStandard, ModeStrict, ModeOff}

// Test 01-POL-05: every restricted method is denied without its grant and
// allowed with it, per mode; the grant that let a call through is reported
// (and audited by the connection, see TestPolicyThroughConn).
func TestRestrictedMethodsNeedGrants(t *testing.T) {
	cases := []struct {
		method, params, targetType string
		grant                      GrantKind
	}{
		{"Runtime.evaluate", `{"expression":"1+1"}`, "page", GrantMainWorld},
		{"Runtime.evaluate", `{"expression":"1+1","contextId":7}`, "worker", GrantMainWorld},
		{"Runtime.callFunctionOn", `{"functionDeclaration":"function(){}"}`, "page", GrantMainWorld},
		{"Runtime.callFunctionOn", `{"functionDeclaration":"function(){}","objectId":"1.2.3"}`, "service_worker", GrantMainWorld},
		{"DOM.resolveNode", `{"backendNodeId":5}`, "page", GrantMainWorld},
		{"Network.setUserAgentOverride", `{"userAgent":"x"}`, "page", GrantFingerprint},
		{"Emulation.setUserAgentOverride", `{"userAgent":"x"}`, "page", GrantFingerprint},
		{"Emulation.setDeviceMetricsOverride", `{"width":1,"height":1,"deviceScaleFactor":1,"mobile":false}`, "page", GrantFingerprint},
		{"Emulation.setTimezoneOverride", `{"timezoneId":"Europe/Berlin"}`, "page", GrantFingerprint},
		{"Emulation.setLocaleOverride", `{"locale":"de-DE"}`, "page", GrantFingerprint},
		{"Emulation.setGeolocationOverride", `{"latitude":1,"longitude":2}`, "page", GrantFingerprint},
		{"Emulation.setHardwareConcurrencyOverride", `{"hardwareConcurrency":8}`, "page", GrantFingerprint},
		{"Emulation.setTouchEmulationEnabled", `{"enabled":true}`, "page", GrantFingerprint},
		{"Emulation.updateScreen", `{}`, "page", GrantFingerprint},
		{"Overlay.highlightNode", `{}`, "page", GrantDebug},
		{"Overlay.enable", ``, "page", GrantDebug},
		{"Browser.crash", ``, "browser", GrantDebug},
		{"Browser.crashGpuProcess", ``, "browser", GrantDebug},
		{"Page.crash", ``, "page", GrantDebug},
		{"Animation.resolveAnimation", `{"animationId":"a"}`, "page", GrantMainWorld},
		{"Emulation.setNavigatorOverrides", `{"platform":"Win32"}`, "page", GrantFingerprint},
		{"Emulation.setVisibleSize", `{"width":1,"height":1}`, "page", GrantFingerprint},
		{"Page.setDeviceMetricsOverride", `{}`, "page", GrantFingerprint},
		{"Page.setGeolocationOverride", `{}`, "page", GrantFingerprint},
		{"Page.setTouchEmulationEnabled", `{"enabled":true}`, "page", GrantFingerprint},
		{"Page.setDeviceOrientationOverride", `{}`, "page", GrantFingerprint},
	}
	for _, tc := range cases {
		t.Run(tc.method+"/"+tc.targetType, func(t *testing.T) {
			for _, mode := range allModes {
				p := NewPolicy(mode)
				// No grant.
				d := check(p, context.Background(), tc.method, tc.params, tc.targetType)
				if mode == ModeOff {
					if d.Verdict != VerdictWarned || !d.Detectable {
						t.Fatalf("%s, no grant: %v, want warned+detectable", mode, d.Verdict)
					}
				} else {
					if d.Verdict != VerdictDenied || action.CodeOf(d.Err()) != CodePolicyDenied || !errors.Is(d.Err(), ErrPolicyDenied) {
						t.Fatalf("%s, no grant: %v %v, want denied CDP_POLICY_DENIED", mode, d.Verdict, d.Err())
					}
					if !strings.Contains(d.Err().Error(), tc.grant.String()) {
						t.Fatalf("denial does not name the missing grant: %v", d.Err())
					}
				}
				// A grant of another kind does not help.
				other := GrantDebug
				if tc.grant == GrantDebug {
					other = GrantFingerprint
				}
				if d := check(p, WithGrant(context.Background(), other, "wrong kind"), tc.method, tc.params, tc.targetType); d.Verdict == VerdictGranted {
					t.Fatalf("%s: granted by a %s grant", mode, other)
				}
				// A grant with no reason is no grant.
				if d := check(p, WithGrant(context.Background(), tc.grant, "  "), tc.method, tc.params, tc.targetType); d.Verdict == VerdictGranted {
					t.Fatalf("%s: granted without a reason", mode)
				}
				// The right grant.
				ctx := WithGrant(context.Background(), tc.grant, "test: "+tc.method)
				d = check(p, ctx, tc.method, tc.params, tc.targetType)
				if mode == ModeStrict && tc.grant == GrantMainWorld {
					if d.Verdict != VerdictDenied || action.CodeOf(d.Err()) != CodeMainWorldRefused {
						t.Fatalf("strict, main-world grant: %v %v, want STEALTH_MAIN_WORLD_REFUSED", d.Verdict, d.Err())
					}
					continue
				}
				if d.Verdict != VerdictGranted || d.Grant == nil || d.Grant.Kind != tc.grant || d.Grant.Reason != "test: "+tc.method {
					t.Fatalf("%s, with grant: %+v", mode, d)
				}
				if d.Detectable != (tc.grant == GrantMainWorld) {
					t.Fatalf("%s: Detectable = %v", mode, d.Detectable)
				}
			}
		})
	}
}

// Banned methods are never sent in standard or strict mode, whatever grants
// the caller holds; ModeOff sends them with a warning.
func TestBannedMethods(t *testing.T) {
	everything := context.Background()
	for _, k := range []GrantKind{GrantMainWorld, GrantFingerprint, GrantDebug} {
		everything = WithGrant(everything, k, "all grants")
	}
	cases := []struct{ method, params string }{
		{"Runtime.enable", ""},
		{"Console.enable", ""},
		{"Debugger.enable", "{}"},
		{"Debugger.setBreakpointByUrl", `{"lineNumber":1}`},
		{"Profiler.start", ""},
		{"HeapProfiler.enable", ""},
		{"DOMDebugger.setDOMBreakpoint", `{}`},
		{"EventBreakpoints.setInstrumentationBreakpoint", `{}`},
		{"Runtime.setAsyncCallStackDepth", `{"maxDepth":32}`},
		{"Runtime.setCustomObjectFormatterEnabled", `{"enabled":true}`},
		{"Runtime.compileScript", `{"expression":"1","sourceURL":"","persistScript":false}`},
		{"Runtime.runScript", `{"scriptId":"1"}`},
		{"Page.setBypassCSP", `{"enabled":true}`},
		{"Page.setBypassCSP", `{"enabled":false}`},
		{"Page.addScriptToEvaluateOnLoad", `{"scriptSource":"1"}`},
		{"Target.exposeDevToolsProtocol", `{"targetId":"T"}`},
		{"Emulation.setAutomationOverride", `{"enabled":true}`},
		{"Page.addScriptToEvaluateOnNewDocument", `{"source":"1"}`},
		{"Page.addScriptToEvaluateOnNewDocument", `{"source":"1","worldName":""}`},
		{"Page.addScriptToEvaluateOnNewDocument", `{"source":"1","WorldName":"w"}`}, // wrong case is not the parameter
		{"Runtime.addBinding", `{"name":"b"}`},
		{"Runtime.addBinding", `{"name":"b","executionContextId":3}`},
		{"Runtime.addBinding", `{"name":"b","executionContextName":"w","executionContextId":3}`},
		{"Target.setAutoAttach", `{"autoAttach":true,"waitForDebuggerOnStart":true}`},
		{"Target.setAutoAttach", `{"autoAttach":true,"waitForDebuggerOnStart":true,"flatten":false}`},
		{"Target.attachToTarget", `{"targetId":"T"}`},
		{"Target.sendMessageToTarget", `{"message":"{}","sessionId":"S"}`},
		{"Network.setCacheDisabled", `{"cacheDisabled":true}`},
		{"Network.setAttachDebugStack", `{"enabled":true}`},
	}
	for _, tc := range cases {
		for _, mode := range allModes {
			d := check(NewPolicy(mode), everything, tc.method, tc.params, "page")
			want := VerdictDenied
			if mode == ModeOff {
				want = VerdictWarned
			}
			if d.Verdict != want {
				t.Errorf("%s %s %s: %v, want %v", mode, tc.method, tc.params, d.Verdict, want)
			}
			if mode != ModeOff && action.CodeOf(d.Err()) != CodePolicyDenied {
				t.Errorf("%s %s: error %v", mode, tc.method, d.Err())
			}
		}
	}
}

// The safe forms of conditionally banned and restricted methods, and the
// methods our own layers need, pass in strict mode without any grant.
func TestAllowedCalls(t *testing.T) {
	cases := []struct{ method, params, targetType string }{
		{"Emulation.setAutomationOverride", `{"enabled":false}`, "page"},
		{"Page.addScriptToEvaluateOnNewDocument", `{"source":"1","worldName":"qwhzkfjeltmd","runImmediately":true}`, "page"},
		{"Runtime.addBinding", `{"name":"b","executionContextName":"qwhzkfjeltmd"}`, "page"},
		{"Target.setAutoAttach", `{"autoAttach":true,"waitForDebuggerOnStart":true,"flatten":true}`, "browser"},
		{"Target.attachToTarget", `{"targetId":"T","flatten":true}`, "browser"},
		{"Runtime.evaluate", `{"expression":"document.title","contextId":12}`, "page"},
		{"Runtime.evaluate", `{"expression":"1","uniqueContextId":"-1.2"}`, "iframe"},
		{"Runtime.callFunctionOn", `{"functionDeclaration":"function(){return this}","objectId":"1.2.3"}`, "page"},
		{"Runtime.callFunctionOn", `{"functionDeclaration":"function(){}","executionContextId":4}`, "page"},
		{"DOM.resolveNode", `{"backendNodeId":5,"executionContextId":4}`, "page"},
		{"Runtime.runIfWaitingForDebugger", "", "worker"},
		{"Runtime.releaseObjectGroup", `{"objectGroup":"g"}`, "page"},
		{"Runtime.getProperties", `{"objectId":"1"}`, "page"},
		{"Runtime.removeBinding", `{"name":"b"}`, "page"},
		{"Page.enable", "", "page"},
		{"Page.createIsolatedWorld", `{"frameId":"F","worldName":"qwhzkfjeltmd","grantUniveralAccess":false}`, "page"},
		{"Page.setLifecycleEventsEnabled", `{"enabled":true}`, "page"},
		{"Network.enable", "", "page"},
		{"Log.enable", "", "page"},
		{"Inspector.enable", "", "page"},
		{"Accessibility.getFullAXTree", "", "page"},
		{"Input.dispatchMouseEvent", `{"type":"mouseMoved","x":1,"y":1}`, "page"},
		{"Browser.getVersion", "", "browser"},
		{"Target.setDiscoverTargets", `{"discover":true}`, "browser"},
		{"Fetch.enable", `{}`, "page"},
		{"Emulation.setFocusEmulationEnabled", `{"enabled":true}`, "page"},
	}
	for _, tc := range cases {
		d := check(NewPolicy(ModeStrict), context.Background(), tc.method, tc.params, tc.targetType)
		if d.Verdict != VerdictAllowed || d.Err() != nil || d.Detectable {
			t.Errorf("%s %s: %+v, want allowed", tc.method, tc.params, d)
		}
	}
}

// Script hygiene: a script that names itself with a sourceURL comment is
// rejected, grant or not.
func TestScriptHygiene(t *testing.T) {
	grant := WithGrant(context.Background(), GrantMainWorld, "eval tool")
	bad := []string{
		`//# sourceURL=pptr:evaluate`,
		`//@ sourceURL=x.js`,
		`/*# sourceURL=x.js */`,
		"(()=>1)()\n//#  sourceURL = anything",
		"1\n//#\vsourceURL=x",
		"1\n//#\u00a0sourceURL=x",
		"1\n//#\ufeffsourceURL=x",
		"1\n/*#\u3000sourceURL=x */",
	}
	for _, src := range bad {
		for method, field := range map[string]string{
			"Runtime.evaluate":                      `"contextId":3,"expression"`,
			"Runtime.callFunctionOn":                `"objectId":"1","functionDeclaration"`,
			"Page.addScriptToEvaluateOnNewDocument": `"worldName":"w","source"`,
		} {
			params := `{` + field + `:` + quote(src) + `}`
			for _, mode := range []Mode{ModeStandard, ModeStrict} {
				d := check(NewPolicy(mode), grant, method, params, "page")
				if d.Verdict != VerdictDenied || d.Rule != "script-hygiene" {
					t.Errorf("%s %s %q: %+v, want denied by script-hygiene", mode, method, src, d)
				}
			}
			if d := check(NewPolicy(ModeOff), grant, method, params, "page"); d.Verdict != VerdictWarned {
				t.Errorf("off %s: %v, want warned", method, d.Verdict)
			}
		}
	}
	// The word alone is fine; only the magic comment names a script.
	ok := `{"contextId":3,"expression":"const sourceURL = location.href; // sourceURL"}`
	if d := check(NewPolicy(ModeStrict), context.Background(), "Runtime.evaluate", ok, "page"); d.Verdict != VerdictAllowed {
		t.Errorf("plain use of the word sourceURL: %+v", d)
	}
}

func quote(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// Parameters the policy cannot read are refused rather than guessed at.
func TestUncheckableParamsAreDenied(t *testing.T) {
	for _, params := range []string{
		`[1,2]`,
		`{"contextId":"seven","expression":"1"}`,
		`{"contextId":3,"contextId":0,"expression":"1"}`,
		`{"expression":`,
	} {
		d := check(NewPolicy(ModeStandard), context.Background(), "Runtime.evaluate", params, "page")
		if d.Verdict != VerdictDenied || d.Rule != "params" {
			t.Errorf("%s: %+v, want denied by params", params, d)
		}
	}
}

func TestParseMode(t *testing.T) {
	for in, want := range map[string]Mode{"": ModeStandard, "standard": ModeStandard, "Strict": ModeStrict, " off ": ModeOff} {
		got, err := ParseMode(in)
		if err != nil || got != want {
			t.Errorf("ParseMode(%q) = %v, %v", in, got, err)
		}
	}
	if _, err := ParseMode("permissive"); err == nil {
		t.Error("unknown mode accepted")
	}
	var m Mode
	if err := m.UnmarshalText([]byte("strict")); err != nil || m != ModeStrict {
		t.Errorf("UnmarshalText: %v %v", m, err)
	}
	if b, _ := ModeOff.MarshalText(); string(b) != "off" {
		t.Errorf("MarshalText: %s", b)
	}
}

func TestRulesIsACopy(t *testing.T) {
	r := Rules()
	if len(r) != len(table) {
		t.Fatalf("Rules() has %d entries, table %d", len(r), len(table))
	}
	r[0].Method = "Changed.method"
	if table[0].Method == "Changed.method" {
		t.Fatal("Rules() exposes the table")
	}
	for _, x := range Rules() {
		if x.Reason == "" {
			t.Errorf("rule %s has no reason", x.Method)
		}
	}
}

func TestGrantsAccumulateWithoutAliasing(t *testing.T) {
	base := WithGrant(context.Background(), GrantDebug, "a")
	c1 := WithGrant(base, GrantFingerprint, "b")
	c2 := WithGrant(base, GrantMainWorld, "c")
	if g := GrantsFrom(c1); len(g) != 2 || g[1].Kind != GrantFingerprint {
		t.Fatalf("c1 grants %+v", g)
	}
	if g := GrantsFrom(c2); len(g) != 2 || g[1].Kind != GrantMainWorld {
		t.Fatalf("c2 grants %+v", g)
	}
	if len(GrantsFrom(base)) != 1 {
		t.Fatal("base context changed")
	}
}

// With a world validator set, a context or world it does not know is
// treated as the main world.
func TestWorldValidator(t *testing.T) {
	p := NewPolicy(ModeStandard)
	var seen []WorldCheck
	p.SetWorldValidator(func(w WorldCheck) bool {
		seen = append(seen, w)
		return w.ContextID == 7 || w.WorldName == "ourworld"
	})
	ctx := context.Background()
	allowed := []struct{ method, params string }{
		{"Runtime.evaluate", `{"expression":"1","contextId":7}`},
		{"Runtime.callFunctionOn", `{"functionDeclaration":"function(){}","executionContextId":7}`},
		{"Runtime.callFunctionOn", `{"functionDeclaration":"function(){}","objectId":"1.2.3"}`},
		{"DOM.resolveNode", `{"backendNodeId":1,"executionContextId":7}`},
		{"Runtime.addBinding", `{"name":"b","executionContextName":"ourworld"}`},
		{"Page.addScriptToEvaluateOnNewDocument", `{"source":"1","worldName":"ourworld"}`},
	}
	for _, c := range allowed {
		if d := check(p, ctx, c.method, c.params, "page"); d.Verdict != VerdictAllowed {
			t.Errorf("%s %s: %+v", c.method, c.params, d)
		}
	}
	refused := []struct{ method, params string }{
		{"Runtime.evaluate", `{"expression":"1","contextId":8}`},
		{"Runtime.evaluate", `{"expression":"1","uniqueContextId":"x"}`},
		{"Runtime.callFunctionOn", `{"functionDeclaration":"function(){}","executionContextId":8}`},
		{"DOM.resolveNode", `{"backendNodeId":1,"executionContextId":8}`},
		{"Runtime.addBinding", `{"name":"b","executionContextName":"theirworld"}`},
		{"Page.addScriptToEvaluateOnNewDocument", `{"source":"1","worldName":"theirworld"}`},
	}
	for _, c := range refused {
		if d := check(p, ctx, c.method, c.params, "page"); d.Verdict != VerdictDenied {
			t.Errorf("%s %s: %+v, want denied", c.method, c.params, d)
		}
	}
	if len(seen) == 0 || seen[0].SessionID != "S1" || seen[0].Method != "Runtime.evaluate" || seen[0].ContextID != 7 {
		t.Fatalf("validator saw %+v", seen)
	}
	// An unknown context with the main-world grant is a granted main-world call.
	g := WithGrant(ctx, GrantMainWorld, "eval tool")
	if d := check(p, g, "Runtime.evaluate", `{"expression":"1","contextId":8}`, "page"); d.Verdict != VerdictGranted {
		t.Fatalf("granted: %+v", d)
	}
	p.SetWorldValidator(nil)
	if d := check(p, ctx, "Runtime.evaluate", `{"expression":"1","contextId":8}`, "page"); d.Verdict != VerdictAllowed {
		t.Fatalf("after removing the validator: %+v", d)
	}
}
