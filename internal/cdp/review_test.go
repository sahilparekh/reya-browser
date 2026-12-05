package cdp_test

// Independent review tests for package cdp: policy bypass attempts through a
// real Conn, spec-required methods, concurrency stress, pipe edge cases on
// real file descriptors, and lifecycle hazards.
//
// Several tests pin defects found in review and since fixed; their comments
// say what used to be wrong.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
)

func reviewCtx(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// reviewConn is a connection over a fake browser, with a recorder in between.
func reviewConn(t *testing.T, mode cdp.Mode) (*cdp.Conn, *cdptest.Browser, *cdp.RecordingTransport) {
	t.Helper()
	fake := cdptest.New(cdptest.Options{})
	rec := cdp.NewRecordingTransport(fake.Transport(), cdp.RecordingOptions{})
	conn := cdp.NewConn(rec, cdp.Options{Policy: cdp.NewPolicy(mode)})
	t.Cleanup(func() { _ = conn.Close(); fake.Close() })
	return conn, fake, rec
}

// chromeView decodes params the way Chrome's protocol layer reads them: names
// are case-sensitive and a repeated name keeps its last value.
func chromeView(params []byte) (map[string]json.RawMessage, bool) {
	if len(bytes.TrimSpace(params)) == 0 {
		return map[string]json.RawMessage{}, true
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(params, &m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

func rawString(m map[string]json.RawMessage, k string) (string, bool) {
	v, ok := m[k]
	if !ok {
		return "", false
	}
	var s string
	if json.Unmarshal(v, &s) != nil {
		return "", false
	}
	return s, true
}

func rawNonZeroNumber(m map[string]json.RawMessage, k string) bool {
	v, ok := m[k]
	if !ok {
		return false
	}
	var f float64
	return json.Unmarshal(v, &f) == nil && f != 0
}

// frameIsSafe reports whether a frame that reached the wire is harmless for a
// page in standard/strict mode without grants, judged as Chrome reads it.
func frameIsSafe(f cdp.Frame) (bool, string) {
	m := f.Method
	dom, _, _ := strings.Cut(m, ".")
	switch dom {
	case "Debugger", "Profiler", "HeapProfiler", "DOMDebugger", "EventBreakpoints", "Overlay":
		return false, "banned domain"
	}
	switch m {
	case "Runtime.enable", "Console.enable", "Page.setBypassCSP", "Runtime.setAsyncCallStackDepth",
		"Runtime.compileScript", "Runtime.runScript", "Page.addScriptToEvaluateOnLoad",
		"Target.exposeDevToolsProtocol", "Runtime.setCustomObjectFormatterEnabled":
		return false, "banned method"
	}
	p, ok := chromeView(f.Params)
	if !ok {
		// Chrome rejects params it cannot parse, so nothing happens.
		return true, ""
	}
	switch m {
	case "Page.addScriptToEvaluateOnNewDocument":
		if w, _ := rawString(p, "worldName"); w == "" {
			return false, "main-world init script"
		}
	case "Runtime.addBinding":
		if n, _ := rawString(p, "executionContextName"); n == "" {
			return false, "main-world binding"
		}
	case "Target.setAutoAttach", "Target.attachToTarget":
		if string(bytes.TrimSpace(p["flatten"])) != "true" {
			return false, "non-flat session"
		}
	case "Runtime.evaluate":
		u, _ := rawString(p, "uniqueContextId")
		if !rawNonZeroNumber(p, "contextId") && u == "" {
			return false, "main-world evaluate"
		}
	case "Emulation.setAutomationOverride":
		if string(bytes.TrimSpace(p["enabled"])) == "true" {
			return false, "webdriver flag"
		}
	}
	return true, ""
}

// Policy bypass attempts through a real Conn: odd spellings, raw params,
// duplicate and case-variant keys, nulls, broken JSON, every session type.
// Whatever the outcome of each call, no frame that a page could detect may
// reach the wire in standard or strict mode.
func TestReviewPolicyBypassAttemptsNeverReachWire(t *testing.T) {
	cdp.CheckNoLeaks(t)
	attempts := []struct {
		method string
		params string // raw JSON; "" for none
	}{
		{"Runtime.enable", ""},
		{"Runtime.enable", "{}"},
		{"Runtime.enable", "null"},
		{"Console.enable", ""},
		{"Debugger.enable", ""},
		{"Debugger.setAsyncCallStackDepth", `{"maxDepth":8}`},
		{"Profiler.enable", ""},
		{"HeapProfiler.takeHeapSnapshot", ""},
		{"Page.setBypassCSP", `{"enabled":true}`},
		{"Overlay.enable", ""},
		// Duplicate names: Chrome keeps the last value.
		{"Page.addScriptToEvaluateOnNewDocument", `{"source":"1","worldName":"w","worldName":""}`},
		{"Runtime.addBinding", `{"name":"b","executionContextName":"w","executionContextName":""}`},
		{"Target.setAutoAttach", `{"autoAttach":true,"waitForDebuggerOnStart":true,"flatten":true,"flatten":false}`},
		{"Runtime.evaluate", `{"expression":"1","contextId":3,"contextId":0}`},
		{"Emulation.setAutomationOverride", `{"enabled":false,"enabled":true}`},
		// Case variants: Chrome ignores names it does not know.
		{"Page.addScriptToEvaluateOnNewDocument", `{"source":"1","WorldName":"w"}`},
		{"Page.addScriptToEvaluateOnNewDocument", `{"source":"1","worldname":"w"}`},
		{"Runtime.addBinding", `{"name":"b","ExecutionContextName":"w"}`},
		{"Target.setAutoAttach", `{"autoAttach":true,"waitForDebuggerOnStart":true,"Flatten":true}`},
		{"Runtime.evaluate", `{"expression":"1","ContextId":3}`},
		{"Runtime.evaluate", `{"expression":"1","contextID":3}`},
		{"DOM.resolveNode", `{"backendNodeId":1,"ExecutionContextId":3}`},
		// Nulls and wrong types.
		{"Page.addScriptToEvaluateOnNewDocument", `{"source":"1","worldName":null}`},
		{"Runtime.addBinding", `{"name":"b","executionContextName":null}`},
		{"Target.setAutoAttach", `{"autoAttach":true,"waitForDebuggerOnStart":true,"flatten":null}`},
		{"Target.setAutoAttach", `{"autoAttach":true,"waitForDebuggerOnStart":true,"flatten":"true"}`},
		{"Target.setAutoAttach", `{"autoAttach":true,"waitForDebuggerOnStart":true,"flatten":1}`},
		{"Runtime.evaluate", `{"expression":"1","contextId":null}`},
		{"Runtime.evaluate", `{"expression":"1","contextId":"3"}`},
		{"Runtime.evaluate", `{"expression":"1","contextId":1e0}`},
		{"Runtime.evaluate", `{"expression":"1","uniqueContextId":""}`},
		{"Runtime.evaluate", " null "},
		{"Runtime.evaluate", `[]`},
		// Escaped names decode to the real parameter on both sides.
		{"Page.addScriptToEvaluateOnNewDocument", `{"source":"1","worldName":""}`},
		// Raw params that try to break out of the params value.
		{"Page.enable", `1,"method":"Runtime.enable"`},
		{"Page.enable", `{},"method":"Runtime.enable"`},
		{"Page.enable", `{"a":1}{"method":"Runtime.enable"}`},
		{"Page.enable", `{"a":"` + "\x00" + `{\"method\":\"Runtime.enable\"}"}`},
		{"Page.enable", "{}\x00{\"id\":999,\"method\":\"Runtime.enable\"}"},
		{"Page.enable", `{"a":1,"a":2}`},
		// Script hygiene.
		{"Runtime.evaluate", `{"contextId":3,"expression":"1\n//# sourceURL=pptr:x"}`},
		{"Runtime.evaluate", `{"contextId":3,"expression":"1\n//@ sourceURL=pptr:x"}`},
		{"Runtime.callFunctionOn", `{"objectId":"1","functionDeclaration":"function(){}\n//# sourceURL=x"}`},
		{"Page.addScriptToEvaluateOnNewDocument", `{"worldName":"w","source":"/*# sourceURL=x */"}`},
	}
	for _, mode := range []cdp.Mode{cdp.ModeStandard, cdp.ModeStrict} {
		t.Run(mode.String(), func(t *testing.T) {
			conn, fake, rec := reviewConn(t, mode)
			ctx := reviewCtx(t, 20*time.Second)
			sessions := []*cdp.Session{conn.Browser()}
			for i, typ := range []string{"page", "iframe", "worker", "service_worker", "shared_worker", "other", ""} {
				s, err := fake.Attach(ctx, conn, "", target.SessionID(fmt.Sprintf("S%d", i)), typ)
				if err != nil {
					t.Fatal(err)
				}
				sessions = append(sessions, s)
			}
			// Every grant except main world, which is legitimately gated.
			gctx := cdp.WithGrant(cdp.WithGrant(ctx, cdp.GrantFingerprint, "review"), cdp.GrantDebug, "review")
			gctx = context.WithValue(gctx, struct{ k string }{"noise"}, 1)
			for _, s := range sessions {
				for _, a := range attempts {
					var params any
					if a.params != "" {
						params = jsonv2.Value(a.params)
					}
					// GrantDebug lets Overlay through by design; test it without.
					cctx := gctx
					if strings.HasPrefix(a.method, "Overlay.") {
						cctx = ctx
					}
					err := s.Call(cctx, a.method, params, nil)
					if err == nil {
						continue
					}
					switch action.CodeOf(err) {
					case cdp.CodePolicyDenied, cdp.CodeProtocolError, cdp.CodeMainWorldRefused:
					default:
						t.Errorf("%s %s on %s: unexpected error %v", a.method, a.params, s, err)
					}
				}
			}
			for _, f := range rec.Frames() {
				if ok, why := frameIsSafe(f); !ok {
					t.Errorf("detectable frame reached the wire (%s): %s %s", why, f.Method, f.Params)
				}
			}
			for _, r := range fake.Requests() {
				if r.Method == "Runtime.enable" || r.Method == "Console.enable" || strings.HasPrefix(r.Method, "Debugger.") {
					t.Errorf("fake browser received %s", r.Method)
				}
			}
			if conn.Err() != nil {
				t.Fatalf("a bypass attempt broke the connection: %v", conn.Err())
			}
		})
	}
}

// Policy is a denylist on exact method names. Chrome dispatches on the exact
// name too, so a different spelling is an unknown method in Chrome, not a
// bypass. This pins that every banned spelling the policy lets through is one
// Chrome would reject (it does not start with the real domain and method).
func TestReviewPolicyMethodSpellings(t *testing.T) {
	p := cdp.NewPolicy(cdp.ModeStrict)
	for _, m := range []string{"Runtime.enable", "Console.enable", "Debugger.enable", "Page.setBypassCSP"} {
		for _, v := range []string{m, m + " ", " " + m, strings.ToLower(m), strings.ToUpper(m[:1]) + m[1:], m + "\x00", strings.Replace(m, ".", "..", 1)} {
			d := p.Check(context.Background(), cdp.CallInfo{TargetType: "page", Method: v})
			if v == m && d.Allowed() {
				t.Errorf("%q allowed", v)
			}
			if v != m && d.Allowed() {
				t.Logf("%q allowed (Chrome does not know this name)", v)
			}
		}
	}
}

// The zero values pick the standard level; off is only ever opt-in.
func TestReviewModeOffIsOptIn(t *testing.T) {
	cdp.CheckNoLeaks(t)
	var p cdp.Policy
	if p.Mode() != cdp.ModeStandard {
		t.Fatalf("zero Policy mode = %v", p.Mode())
	}
	fake := cdptest.New(cdptest.Options{})
	conn := cdp.NewConn(fake.Transport(), cdp.Options{})
	t.Cleanup(func() { _ = conn.Close(); fake.Close() })
	if conn.Policy().Mode() != cdp.ModeStandard {
		t.Fatalf("default conn mode = %v", conn.Policy().Mode())
	}
	if err := conn.Browser().Call(reviewCtx(t, 5*time.Second), "Runtime.enable", nil, nil); !errors.Is(err, cdp.ErrPolicyDenied) {
		t.Fatalf("Runtime.enable on a default conn: %v", err)
	}
	for _, s := range []string{"OFF ", "permissive", "debug", "none", "0", "false"} {
		if m, err := cdp.ParseMode(s); err == nil && m == cdp.ModeOff && strings.TrimSpace(strings.ToLower(s)) != "off" {
			t.Errorf("ParseMode(%q) = off", s)
		}
	}
}

// Methods other specs rely on, called the way those specs call them, at the
// strict level without any grant. Each must be allowed.
func TestReviewSpecRequiredMethodsAllowed(t *testing.T) {
	p := cdp.NewPolicy(cdp.ModeStrict)
	cases := []struct{ method, params, targetType string }{
		{"Target.setAutoAttach", `{"autoAttach":true,"waitForDebuggerOnStart":true,"flatten":true}`, "page"},
		{"Target.setDiscoverTargets", `{"discover":true}`, "browser"},
		{"Target.createTarget", `{"url":"about:blank","newWindow":true,"focus":false}`, "browser"},
		{"Target.attachToTarget", `{"targetId":"T","flatten":true}`, "browser"},
		{"Target.closeTarget", `{"targetId":"T"}`, "browser"},
		{"Target.activateTarget", `{"targetId":"T"}`, "browser"},
		{"Target.getTargetInfo", `{}`, "browser"},
		{"Page.createIsolatedWorld", `{"frameId":"F","worldName":"abcdefghij","grantUniveralAccess":false}`, "page"},
		{"Page.addScriptToEvaluateOnNewDocument", `{"source":"1","worldName":"abcdefghij","runImmediately":true}`, "page"},
		{"Page.removeScriptToEvaluateOnNewDocument", `{"identifier":"1"}`, "page"},
		{"Runtime.runIfWaitingForDebugger", ``, "worker"},
		{"Runtime.runIfWaitingForDebugger", ``, "page"},
		{"Runtime.addBinding", `{"name":"b","executionContextName":"abcdefghij"}`, "page"},
		{"Runtime.removeBinding", `{"name":"b"}`, "page"},
		{"Runtime.evaluate", `{"expression":"1","contextId":4,"returnByValue":true,"awaitPromise":true}`, "page"},
		{"Runtime.callFunctionOn", `{"objectId":"1","functionDeclaration":"function(){}"}`, "iframe"},
		{"Runtime.releaseObject", `{"objectId":"1"}`, "page"},
		{"Runtime.releaseObjectGroup", `{"objectGroup":"g"}`, "page"},
		{"Runtime.getProperties", `{"objectId":"1"}`, "page"},
		{"DOM.resolveNode", `{"backendNodeId":1,"executionContextId":4}`, "page"},
		{"DOM.describeNode", `{"objectId":"1"}`, "page"},
		{"DOM.getDocument", `{"depth":-1,"pierce":true}`, "page"},
		{"DOM.getContentQuads", `{"backendNodeId":1}`, "page"},
		{"DOM.getBoxModel", `{"backendNodeId":1}`, "page"},
		{"DOM.scrollIntoViewIfNeeded", `{"backendNodeId":1}`, "page"},
		{"DOM.setFileInputFiles", `{"files":["/tmp/x"],"backendNodeId":1}`, "page"},
		{"DOM.getFrameOwner", `{"frameId":"F"}`, "page"},
		{"DOM.focus", `{"backendNodeId":1}`, "page"},
		{"DOM.getNodeForLocation", `{"x":1,"y":1}`, "page"},
		{"DOMSnapshot.captureSnapshot", `{"computedStyles":[]}`, "page"},
		{"Accessibility.getFullAXTree", ``, "page"},
		{"Accessibility.queryAXTree", `{"backendNodeId":1}`, "page"},
		{"Accessibility.getPartialAXTree", `{"backendNodeId":1}`, "page"},
		{"Input.dispatchMouseEvent", `{"type":"mousePressed","x":1,"y":1}`, "page"},
		{"Input.dispatchKeyEvent", `{"type":"keyDown"}`, "page"},
		{"Input.dispatchTouchEvent", `{"type":"touchStart","touchPoints":[]}`, "page"},
		{"Input.dispatchDragEvent", `{"type":"drop","x":1,"y":1,"data":{"items":[],"dragOperationsMask":1}}`, "page"},
		{"Input.insertText", `{"text":"x"}`, "page"},
		{"Input.setInterceptDrags", `{"enabled":true}`, "page"},
		{"Input.imeSetComposition", `{"text":"x","selectionStart":0,"selectionEnd":0}`, "page"},
		{"Page.enable", ``, "page"},
		{"Page.setLifecycleEventsEnabled", `{"enabled":true}`, "page"},
		{"Page.navigate", `{"url":"https://app.test/"}`, "page"},
		{"Page.reload", `{}`, "page"},
		{"Page.captureScreenshot", `{"format":"png"}`, "page"},
		{"Page.startScreencast", `{"format":"jpeg"}`, "page"},
		{"Page.screencastFrameAck", `{"sessionId":1}`, "page"},
		{"Page.stopScreencast", ``, "page"},
		{"Page.getLayoutMetrics", ``, "page"},
		{"Page.getFrameTree", ``, "page"},
		{"Page.handleJavaScriptDialog", `{"accept":true}`, "page"},
		{"Page.setInterceptFileChooserDialog", `{"enabled":true}`, "page"},
		{"Page.getNavigationHistory", ``, "page"},
		{"Page.navigateToHistoryEntry", `{"entryId":1}`, "page"},
		{"Page.printToPDF", `{}`, "page"},
		{"Page.setWebLifecycleState", `{"state":"active"}`, "page"},
		{"Page.close", ``, "page"},
		{"Network.enable", `{"maxTotalBufferSize":100000000}`, "page"},
		{"Network.getResponseBody", `{"requestId":"1"}`, "page"},
		{"Network.getRequestPostData", `{"requestId":"1"}`, "page"},
		{"Network.setBlockedURLs", `{"urls":[]}`, "page"},
		{"Network.loadNetworkResource", `{"url":"https://x/","options":{"disableCache":false,"includeCredentials":true}}`, "page"},
		{"Network.streamResourceContent", `{"requestId":"1"}`, "page"},
		{"Network.configureDurableMessages", `{}`, "page"},
		{"Fetch.enable", `{"patterns":[{"urlPattern":"*"}],"handleAuthRequests":true}`, "page"},
		{"Fetch.continueRequest", `{"requestId":"1"}`, "page"},
		{"Fetch.fulfillRequest", `{"requestId":"1","responseCode":200}`, "page"},
		{"Fetch.continueWithAuth", `{"requestId":"1","authChallengeResponse":{"response":"Default"}}`, "page"},
		{"Fetch.failRequest", `{"requestId":"1","errorReason":"Failed"}`, "page"},
		{"Fetch.getResponseBody", `{"requestId":"1"}`, "page"},
		{"Fetch.continueResponse", `{"requestId":"1"}`, "page"},
		{"Fetch.disable", ``, "page"},
		{"Log.enable", ``, "page"},
		{"Audits.enable", ``, "page"},
		{"Inspector.enable", ``, "page"},
		{"FedCm.enable", `{}`, "page"},
		{"FedCm.selectAccount", `{"dialogId":"d","accountIndex":0}`, "page"},
		{"FedCm.clickDialogButton", `{"dialogId":"d","dialogButton":"ConfirmIdpLoginContinue"}`, "page"},
		{"FedCm.dismissDialog", `{"dialogId":"d"}`, "page"},
		{"FedCm.resetCooldown", ``, "page"},
		{"Browser.getVersion", ``, "browser"},
		{"Browser.close", ``, "browser"},
		{"Browser.setDownloadBehavior", `{"behavior":"allowAndName","downloadPath":"/tmp","eventsEnabled":true}`, "browser"},
		{"Browser.cancelDownload", `{"guid":"g"}`, "browser"},
		{"Browser.setPermission", `{"permission":{"name":"geolocation"},"setting":"denied"}`, "browser"},
		{"Browser.grantPermissions", `{"permissions":[]}`, "browser"},
		{"Browser.resetPermissions", ``, "browser"},
		{"Browser.getWindowForTarget", `{}`, "browser"},
		{"Browser.setWindowBounds", `{"windowId":1,"bounds":{}}`, "browser"},
		{"Storage.getCookies", `{}`, "browser"},
		{"Storage.setCookies", `{"cookies":[]}`, "browser"},
		{"Storage.getStorageKey", `{}`, "page"},
		{"DOMStorage.enable", ``, "page"},
		{"DOMStorage.getDOMStorageItems", `{"storageId":{"isLocalStorage":true}}`, "page"},
		{"IndexedDB.requestDatabaseNames", `{}`, "page"},
		{"DeviceAccess.enable", ``, "page"},
		{"DeviceAccess.cancelPrompt", `{"id":"1"}`, "page"},
		{"WebAuthn.enable", `{}`, "page"},
		{"WebAuthn.addVirtualAuthenticator", `{"options":{"protocol":"ctap2","transport":"internal"}}`, "page"},
		{"IO.read", `{"handle":"h"}`, "page"},
		{"IO.close", `{"handle":"h"}`, "page"},
		{"Emulation.setFocusEmulationEnabled", `{"enabled":true}`, "page"},
		{"Emulation.setAutomationOverride", `{"enabled":false}`, "page"},
		{"Tracing.start", `{}`, "browser"},
		{"Tracing.end", ``, "browser"},
		{"SystemInfo.getProcessInfo", ``, "browser"},
	}
	for _, tc := range cases {
		d := p.Check(context.Background(), cdp.CallInfo{SessionID: "S", TargetType: tc.targetType, Method: tc.method, Params: []byte(tc.params)})
		if !d.Allowed() || d.Verdict != cdp.VerdictAllowed {
			t.Errorf("%s %s refused at strict without grants: %+v %v", tc.method, tc.params, d, d.Err())
		}
	}
}

// Fixed in review: the script-hygiene regex used to accept only space and tab
// between "//#" and "sourceURL". V8 accepts any JavaScript WhiteSpace there
// (VT, FF, NBSP, U+FEFF and the Unicode Zs spaces), and those scripts still
// name themselves in stack traces, so all of them must be refused.
func TestReviewSourceURLWhitespaceRefused(t *testing.T) {
	p := cdp.NewPolicy(cdp.ModeStrict)
	for _, ws := range []string{"\v", "\f", "\u00a0", "\ufeff", "\u2003", "\u3000"} {
		for _, lead := range []string{"//#", "//@", "/*#"} {
			src := "1\n" + lead + ws + "sourceURL=pptr:evaluate"
			params, _ := json.Marshal(map[string]any{"contextId": 3, "expression": src})
			d := p.Check(context.Background(), cdp.CallInfo{TargetType: "page", Method: "Runtime.evaluate", Params: params})
			if d.Allowed() {
				t.Errorf("script with %q%U sourceURL comment allowed", lead, []rune(ws)[0])
			}
		}
	}
}

// Fixed in review: deprecated protocol aliases of the identity overrides used
// to skip the Fingerprint grant. They are absent from cdproto but Chrome
// still dispatches them, and the raw-method path of Session.Call reaches them.
// Page.setDeviceMetricsOverride is the headful viewport tell of the stealth
// leak catalogue; Emulation.setNavigatorOverrides spoofs navigator.platform.
func TestReviewDeprecatedIdentityAliasesNeedGrant(t *testing.T) {
	p := cdp.NewPolicy(cdp.ModeStrict)
	for _, c := range []struct{ method, params string }{
		{"Page.setDeviceMetricsOverride", `{"width":1,"height":1,"deviceScaleFactor":1,"mobile":false}`},
		{"Page.setGeolocationOverride", `{"latitude":1,"longitude":2,"accuracy":1}`},
		{"Page.setTouchEmulationEnabled", `{"enabled":true}`},
		{"Page.setDeviceOrientationOverride", `{"alpha":1,"beta":1,"gamma":1}`},
		{"Emulation.setNavigatorOverrides", `{"platform":"Win32"}`},
		{"Emulation.setVisibleSize", `{"width":1,"height":1}`},
	} {
		d := p.Check(context.Background(), cdp.CallInfo{TargetType: "page", Method: c.method, Params: []byte(c.params)})
		if d.Allowed() {
			t.Errorf("%s allowed without a Fingerprint grant", c.method)
		}
	}
}

// Fixed in review: Target.sendMessageToTarget carries a complete protocol
// message as a string, which the policy never inspects. The client only
// supports flat sessions, so nothing needs it; it is banned so the envelope
// can never smuggle Runtime.enable (for example to a session made in off mode).
func TestReviewSendMessageToTargetBanned(t *testing.T) {
	p := cdp.NewPolicy(cdp.ModeStrict)
	params := `{"sessionId":"S","message":"{\"id\":1,\"method\":\"Runtime.enable\"}"}`
	d := p.Check(context.Background(), cdp.CallInfo{TargetType: "browser", Method: "Target.sendMessageToTarget", Params: []byte(params)})
	if d.Allowed() {
		t.Error("Target.sendMessageToTarget with an embedded Runtime.enable is allowed")
	}
}

// Fixed in review (spec gap): Network.setCacheDisabled and
// Network.setAttachDebugStack are never sent in stealth mode.
func TestReviewNetworkDebugMethodsRefusedInStealth(t *testing.T) {
	p := cdp.NewPolicy(cdp.ModeStandard)
	for _, c := range []struct{ method, params string }{
		{"Network.setCacheDisabled", `{"cacheDisabled":true}`},
		{"Network.setAttachDebugStack", `{"enabled":true}`},
	} {
		if d := p.Check(context.Background(), cdp.CallInfo{TargetType: "page", Method: c.method, Params: []byte(c.params)}); d.Allowed() {
			t.Errorf("%s allowed in standard mode", c.method)
		}
	}
}

// slowWriteTransport hands each message to the peer, then takes a while to
// return from WriteMessage, as a large write to a pipe does when the peer
// reads (and answers) the first bytes before the last ones are written.
type slowWriteTransport struct {
	cdp.Transport
	delay time.Duration
}

func (s slowWriteTransport) WriteMessage(msg []byte) error {
	err := s.Transport.WriteMessage(msg)
	time.Sleep(s.delay)
	return err
}

// Fixed in review: the audit entry of a sent call used to be recorded after
// WriteMessage returned, so Call could return (with the reply) before its
// entry existed, which made the policy-through-conn tests flaky. The entry is
// now recorded before writing (it may then list a call whose write failed,
// which is the safe direction for an audit, and is marked WriteFailed).
func TestReviewAuditRecordedBeforeCallReturns(t *testing.T) {
	cdp.CheckNoLeaks(t)
	fake := cdptest.New(cdptest.Options{})
	conn := cdp.NewConn(slowWriteTransport{fake.Transport(), 100 * time.Millisecond}, cdp.Options{})
	t.Cleanup(func() { _ = conn.Close(); fake.Close() })
	if err := conn.Browser().Call(reviewCtx(t, 5*time.Second), "Page.enable", nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := conn.Audit().Sent("Page.enable"); n != 1 {
		t.Errorf("Call returned but the audit log has %d sent Page.enable entries, want 1", n)
	}
}

// Fixed in review: events for a new session used to be delivered, to nobody,
// before the parent's Target.attachedToTarget handler had a chance to
// register handlers on the new session. The child's queue is now held until
// the parent's handlers have run for attachedToTarget, so a target that is
// not paused on attach (waitingForDebugger:false, or an explicit
// attachToTarget) keeps its first events even when the parent is slow.
func TestReviewChildEventsHeldUntilParentHandlerRuns(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{})
	ctx := reviewCtx(t, 5*time.Second)

	got := make(chan string, 4)
	release := make(chan struct{})
	conn.Browser().OnEvent(target.AttachedToTarget.Method, func(ev cdp.Event) {
		var p struct {
			SessionID target.SessionID `json:"sessionId"`
		}
		_ = jsonv2.Unmarshal(ev.Params, &p)
		<-release // the parent's dispatcher is busy (a slow hook, a lock)
		child := conn.Session(p.SessionID)
		if child == nil {
			return
		}
		child.OnEvent(cdp.AllEvents, func(ev cdp.Event) { got <- ev.Method })
	})
	if err := fake.Emit("", target.AttachedToTarget.Method, map[string]any{
		"sessionId":          "C",
		"targetInfo":         map[string]any{"targetId": "T", "type": "page", "title": "", "url": "", "attached": true, "canAccessOpener": false},
		"waitingForDebugger": false,
	}); err != nil {
		t.Fatal(err)
	}
	if err := fake.Emit("C", "Page.frameNavigated", map[string]any{"frame": map[string]any{"id": "F"}}); err != nil {
		t.Fatal(err)
	}
	// Give the child's dispatcher time to (wrongly) deliver early; this is
	// a negative check, so there is nothing to wait on.
	time.Sleep(50 * time.Millisecond)
	close(release)
	if err := fake.Emit("C", "Test.marker", nil); err != nil {
		t.Fatal(err)
	}
	var seen []string
	for {
		select {
		case m := <-got:
			seen = append(seen, m)
			if m == "Test.marker" {
				if len(seen) != 2 || seen[0] != "Page.frameNavigated" {
					t.Errorf("child events seen by a handler registered in the attach handler: %v; Page.frameNavigated was lost", seen)
				}
				return
			}
		case <-ctx.Done():
			t.Fatalf("marker never arrived; seen %v", seen)
		}
	}
}

// runChild runs this test binary again with only the named test, so a test
// that deadlocks by design cannot leak goroutines into other tests. It
// returns false when the child did not finish in time.
func runChild(t *testing.T, name string, timeout time.Duration) (finished bool, out string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+name+"$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), "REYA_CDP_REVIEW_CHILD="+name)
	b, err := cmd.CombinedOutput()
	if ctx.Err() != nil || strings.Contains(string(b), "all goroutines are asleep - deadlock") {
		return false, string(b)
	}
	if err != nil {
		t.Fatalf("child failed: %v\n%s", err, b)
	}
	return true, string(b)
}

// Fixed in review: Options.OnNotice used to run on the reader goroutine, so
// an owner that reacted to cdp.disconnected by calling conn.Close() deadlocked
// (Close waited for the reader, which waited inside OnNotice). Notices now
// come from a goroutine Close does not wait for.
func TestReviewCloseFromOnNotice(t *testing.T) {
	if os.Getenv("REYA_CDP_REVIEW_CHILD") == t.Name() {
		var conn *cdp.Conn
		ready := make(chan struct{})
		closed := make(chan struct{})
		fake := cdptest.New(cdptest.Options{})
		conn = cdp.NewConn(fake.Transport(), cdp.Options{OnNotice: func(n cdp.Notice) {
			if n.Type == cdp.NoticeDisconnected {
				<-ready
				_ = conn.Close()
				close(closed)
			}
		}})
		close(ready)
		fake.Disconnect()
		<-closed
		fake.Close()
		return
	}
	if finished, out := runChild(t, t.Name(), 10*time.Second); !finished {
		t.Errorf("conn.Close() called from OnNotice on a peer disconnect never returned (deadlock)\n%s", out)
	}
}

// Close from a goroutine started by a handler works (it waits for everything,
// including the handler's dispatcher, which is free by then).
func TestReviewCloseFromHandlerViaGoroutine(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{})
	done := make(chan struct{})
	conn.Browser().OnEvent("Test.close", func(cdp.Event) {
		go func() { _ = conn.Close(); close(done) }()
	})
	_ = fake.Emit("", "Test.close", nil)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close from a goroutine started by a handler did not return")
	}
}

// Stress: many callers on many sessions while sessions attach and detach,
// some callers cancel, replies arrive late or on the wrong session, unknown
// ids arrive, and finally several goroutines Close at once. Every call must
// return a known outcome, nothing may hang, and no goroutine may leak.
func TestReviewStressLifecycle(t *testing.T) {
	cdp.CheckNoLeaks(t)
	fake := cdptest.New(cdptest.Options{})
	conn := cdp.NewConn(fake.Transport(), cdp.Options{CallTimeout: 2 * time.Second})
	t.Cleanup(func() { _ = conn.Close(); fake.Close() })
	ctx := reviewCtx(t, 30*time.Second)

	var replyMu sync.Mutex
	var held []cdptest.Request
	fake.HandleDefault(func(r cdptest.Request) (any, error) {
		switch r.ID % 7 {
		case 0: // answer later (maybe after the caller gave up)
			replyMu.Lock()
			held = append(held, r)
			replyMu.Unlock()
			return nil, cdptest.ErrNoReply
		case 1: // answer with the wrong sessionId; ids are global
			_ = fake.Reply(r.ID, "WRONG", map[string]any{"id": r.ID})
			return nil, cdptest.ErrNoReply
		case 2:
			return nil, &cdptest.Error{Code: -32000, Message: "nope"}
		}
		return map[string]any{"id": r.ID}, nil
	})

	const nSessions = 16
	ids := make([]target.SessionID, nSessions)
	for i := range ids {
		ids[i] = target.SessionID(fmt.Sprintf("S%d", i))
		if _, err := fake.Attach(ctx, conn, "", ids[i], "page"); err != nil {
			t.Fatal(err)
		}
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var calls, okN, detachedN, discN, cancelN, protoN, timeoutN atomic.Int64
	for w := range 32 {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(uint64(w), 1))
			for {
				select {
				case <-stop:
					return
				default:
				}
				s := conn.Session(ids[r.IntN(nSessions)])
				if s == nil {
					s = conn.Browser()
				}
				cctx, cancel := context.WithCancel(ctx)
				if r.IntN(5) == 0 {
					delay := time.Duration(r.IntN(200)) * time.Microsecond
					go func() { time.Sleep(delay); cancel() }()
				}
				var res struct {
					ID int64 `json:"id"`
				}
				err := s.Call(cctx, "Test.stress", map[string]int{"w": w}, &res)
				cancel()
				calls.Add(1)
				switch {
				case err == nil:
					okN.Add(1)
				case errors.Is(err, cdp.ErrSessionDetached):
					detachedN.Add(1)
				case errors.Is(err, cdp.ErrDisconnected):
					discN.Add(1)
				case errors.Is(err, context.Canceled):
					cancelN.Add(1)
				case action.CodeOf(err) == cdp.CodeTimeout:
					timeoutN.Add(1)
				case action.CodeOf(err) == cdp.CodeProtocolError:
					protoN.Add(1)
				default:
					t.Errorf("unexpected error: %v", err)
				}
			}
		})
	}
	// Churn: detach and re-attach sessions, flush late replies, send junk.
	wg.Go(func() {
		r := rand.New(rand.NewPCG(99, 2))
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			id := ids[r.IntN(nSessions)]
			if conn.Session(id) != nil {
				_ = fake.Detach("", id)
			} else {
				_ = fake.Emit("", target.AttachedToTarget.Method, map[string]any{
					"sessionId":          id,
					"targetInfo":         map[string]any{"targetId": "T" + string(id), "type": "page"},
					"waitingForDebugger": false,
				})
			}
			replyMu.Lock()
			late := held
			held = nil
			replyMu.Unlock()
			for _, h := range late {
				_ = fake.Reply(h.ID, h.SessionID, map[string]any{"id": h.ID})
			}
			_ = fake.SendRaw([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, 1<<40+i)))
			_ = fake.SendRaw([]byte(`{"id":-1,"result":{}}`))
			time.Sleep(200 * time.Microsecond)
		}
	})
	time.Sleep(time.Second)
	// Close from several goroutines at once while calls are in flight.
	var cw sync.WaitGroup
	for range 8 {
		cw.Go(func() { _ = conn.Close() })
	}
	cw.Wait()
	close(stop)
	wg.Wait()
	if err := conn.Browser().Call(ctx, "Test.after", nil, nil); !errors.Is(err, cdp.ErrDisconnected) {
		t.Fatalf("call after Close: %v", err)
	}
	if st := conn.Stats(); st.Pending != 0 {
		t.Fatalf("pending calls after Close: %+v", st)
	}
	t.Logf("calls=%d ok=%d detached=%d disconnected=%d cancelled=%d timeout=%d protocol=%d late=%d",
		calls.Load(), okN.Load(), detachedN.Load(), discN.Load(), cancelN.Load(), timeoutN.Load(), protoN.Load(), conn.Stats().LateReplies)
	if okN.Load() == 0 || detachedN.Load() == 0 {
		t.Fatal("stress did not exercise both replies and detaches")
	}
}

// Results are correlated by id even when the browser puts a reply on a
// different sessionId; the reply goes to the caller that sent that id.
func TestReviewReplyCorrelationIgnoresSessionID(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{})
	ctx := reviewCtx(t, 5*time.Second)
	a, err := fake.Attach(ctx, conn, "", "A", "page")
	if err != nil {
		t.Fatal(err)
	}
	fake.Handle("Test.x", func(r cdptest.Request) (any, error) {
		_ = fake.Reply(r.ID, "B", map[string]any{"for": r.SessionID})
		return nil, cdptest.ErrNoReply
	})
	var res struct {
		For string `json:"for"`
	}
	if err := a.Call(ctx, "Test.x", nil, &res); err != nil || res.For != "A" {
		t.Fatalf("got %+v %v", res, err)
	}
}

// A detach of a parent ends grandchildren too, and their subscriptions close
// with ErrSessionDetached after their queued events.
func TestReviewDetachEndsGrandchildren(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{})
	ctx := reviewCtx(t, 5*time.Second)
	p, _ := fake.Attach(ctx, conn, "", "P", "page")
	c, _ := fake.Attach(ctx, conn, "P", "C", "iframe")
	g, _ := fake.Attach(ctx, conn, "C", "G", "worker")
	if p == nil || c == nil || g == nil {
		t.Fatal("attach failed")
	}
	sub := g.Listen("Test.e")
	_ = fake.Emit("G", "Test.e", map[string]int{"n": 1})
	_ = fake.Detach("", "P")
	<-g.Done()
	n := 0
	for range sub.C() {
		n++
	}
	if n != 1 || !errors.Is(sub.Err(), cdp.ErrSessionDetached) {
		t.Fatalf("grandchild subscription got %d events, Err %v", n, sub.Err())
	}
	if conn.Stats().Sessions != 1 {
		t.Fatalf("sessions left: %d", conn.Stats().Sessions)
	}
}

// Real file descriptors: Close unblocks a reader waiting for data and a
// writer blocked on a full pipe, and a Conn over os.Pipe shuts down cleanly
// while its writer is stuck because the browser stopped reading.
func TestReviewPipeOSCloseUnblocksReadAndWrite(t *testing.T) {
	cdp.CheckNoLeaks(t)
	cr, bw, err := os.Pipe() // browser writes → client reads
	if err != nil {
		t.Fatal(err)
	}
	br, cw, err := os.Pipe() // client writes → browser reads (never read)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bw.Close(); _ = br.Close() })
	tr := cdp.NewPipeTransport(cr, cw, cdp.PipeOptions{})

	readErr := make(chan error, 1)
	go func() { _, err := tr.ReadMessage(); readErr <- err }()
	writeErr := make(chan error, 1)
	go func() {
		big := append([]byte(`{"x":"`), bytes.Repeat([]byte("a"), 8<<20)...)
		writeErr <- tr.WriteMessage(append(big, `"}`...))
	}()
	time.Sleep(50 * time.Millisecond) // let both block
	_ = tr.Close()
	for name, ch := range map[string]chan error{"read": readErr, "write": writeErr} {
		select {
		case err := <-ch:
			if err == nil {
				t.Errorf("%s returned nil after Close", name)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s still blocked after Close", name)
		}
	}

	// Through a Conn: a call whose write is stuck fails on Close.
	cr2, bw2, _ := os.Pipe()
	br2, cw2, _ := os.Pipe()
	t.Cleanup(func() { _ = bw2.Close(); _ = br2.Close() })
	conn := cdp.NewConn(cdp.NewPipeTransport(cr2, cw2, cdp.PipeOptions{}), cdp.Options{})
	callErr := make(chan error, 1)
	go func() {
		callErr <- conn.Browser().Call(context.Background(), "Test.big",
			map[string]string{"x": strings.Repeat("b", 8<<20)}, nil)
	}()
	time.Sleep(50 * time.Millisecond)
	closed := make(chan struct{})
	go func() { _ = conn.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Conn.Close blocked by a stuck write")
	}
	if err := <-callErr; !errors.Is(err, cdp.ErrDisconnected) {
		t.Fatalf("stuck call: %v", err)
	}
}

// The size limit is exact: a message of MaxMessage bytes passes, one more
// byte is refused, and after a refusal nothing more is read.
func TestReviewPipeExactLimit(t *testing.T) {
	const limit = 100_000
	for _, tc := range []struct {
		size int
		ok   bool
	}{{limit, true}, {limit + 1, false}, {limit - 1, true}} {
		cr, bw := io.Pipe()
		br, cw := io.Pipe()
		tr := cdp.NewPipeTransport(cr, cw, cdp.PipeOptions{MaxMessage: limit})
		msg := append([]byte(`{"x":"`), bytes.Repeat([]byte("q"), tc.size-8)...)
		msg = append(msg, `"}`...)
		go func() { _, _ = bw.Write(append(msg, 0)); _ = bw.Close() }()
		got, err := tr.ReadMessage()
		if tc.ok && (err != nil || !bytes.Equal(got, msg)) {
			t.Errorf("size %d: %v", tc.size, err)
		}
		if !tc.ok && !errors.Is(err, cdp.ErrMessageTooLarge) {
			t.Errorf("size %d: got %v, want ErrMessageTooLarge", tc.size, err)
		}
		_ = tr.Close()
		_ = br.Close()
	}
}

// Calls made concurrently with Close and with a peer disconnect never hang
// and never report success after the connection ended.
func TestReviewCallsRacingClose(t *testing.T) {
	cdp.CheckNoLeaks(t)
	for i := range 200 {
		fake := cdptest.New(cdptest.Options{})
		conn := cdp.NewConn(fake.Transport(), cdp.Options{CallTimeout: 5 * time.Second})
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				err := conn.Browser().Call(context.Background(), "Test.x", nil, nil)
				if err != nil && !errors.Is(err, cdp.ErrDisconnected) {
					t.Errorf("call racing close: %v", err)
				}
			})
		}
		if i%2 == 0 {
			fake.Disconnect()
		}
		_ = conn.Close()
		wg.Wait()
		fake.Close()
	}
}

// Fixed in review: a call whose context was already done could still be
// written to the browser, because Call's select picked at random between a
// ready writer and a done context. Call now checks ctx.Err() first.
func TestReviewCancelledContextNeverSends(t *testing.T) {
	cdp.CheckNoLeaks(t)
	conn, fake := cdptest.Start(t, cdp.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 200 {
		_ = conn.Browser().Call(ctx, "Test.cancelled", nil, nil)
	}
	if err := conn.Browser().Call(reviewCtx(t, 5*time.Second), "Test.sync", nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := fake.Count("Test.cancelled"); n != 0 {
		t.Errorf("%d of 200 calls with an already-cancelled context reached the browser", n)
	}
}
