package cdp

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"

	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/sahilparekh/reya-browser/internal/action"
)

// The stealth call policy. Every Session.Call passes Policy.Check before a
// byte is written, so no caller can send a method that the table forbids.
//
// The table is a denylist. Methods not named here are sent. Each entry either
// bans a method outright (pages can detect it, and nothing we do needs it) or
// requires a typed grant in the call's context (the call is sometimes needed,
// but only by one owner and only on purpose). Script parameters are also
// checked: a script that names itself with a sourceURL comment would show up
// in stack traces that page code can read.

// Mode is the stealth level the policy enforces.
type Mode uint8

// Modes. The zero value is ModeStandard.
const (
	// ModeStandard sends no banned method. Main-world calls are allowed with
	// a GrantMainWorld, and each one is reported as detectable.
	ModeStandard Mode = iota

	// ModeStrict is ModeStandard, except main-world calls are refused even
	// with a grant (CodeMainWorldRefused).
	ModeStrict

	// ModeOff is for debugging only. Calls that the other modes refuse are
	// sent anyway, and each one is reported as a warning and as detectable.
	ModeOff
)

// String returns the mode's configuration name.
func (m Mode) String() string {
	switch m {
	case ModeStandard:
		return "standard"
	case ModeStrict:
		return "strict"
	case ModeOff:
		return "off"
	default:
		return fmt.Sprintf("mode(%d)", uint8(m))
	}
}

// ParseMode parses a configuration name ("off", "standard", "strict"). The
// empty string means ModeStandard.
func ParseMode(s string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "standard":
		return ModeStandard, nil
	case "strict":
		return ModeStrict, nil
	case "off":
		return ModeOff, nil
	}
	return ModeStandard, fmt.Errorf("cdp: unknown stealth mode %q (want off, standard or strict)", s)
}

// Verdict is the outcome of a policy check.
type Verdict uint8

// Verdicts.
const (
	// VerdictAllowed: no rule applies; the call is sent.
	VerdictAllowed Verdict = iota
	// VerdictGranted: a restricted call is sent because the context carried
	// the grant it needs.
	VerdictGranted
	// VerdictWarned: the call breaks a rule but is sent because the mode is
	// ModeOff.
	VerdictWarned
	// VerdictDenied: the call is not sent.
	VerdictDenied
)

// String returns the verdict's lower-case name.
func (v Verdict) String() string {
	switch v {
	case VerdictAllowed:
		return "allowed"
	case VerdictGranted:
		return "granted"
	case VerdictWarned:
		return "warned"
	case VerdictDenied:
		return "denied"
	default:
		return fmt.Sprintf("verdict(%d)", uint8(v))
	}
}

// CallInfo describes one outgoing call for Policy.Check.
type CallInfo struct {
	SessionID  string
	TargetType string // "page", "iframe", "worker", "browser", …
	Method     string
	Params     []byte // the JSON params as they will be sent; nil for none
}

// Decision is the result of Policy.Check.
type Decision struct {
	Verdict Verdict
	// Rule names the rule that matched: a method or "Domain.*" pattern from
	// the table, "script-hygiene" or "params". Empty for VerdictAllowed.
	Rule string
	// Reason explains the rule in plain words.
	Reason string
	// Grant is the grant that let a restricted call through (VerdictGranted).
	Grant *Grant
	// Detectable is true when the call is sent but pages can observe it:
	// a granted main-world call, or anything sent in ModeOff that the other
	// modes refuse.
	Detectable bool

	err error
}

// Allowed reports whether the call may be sent.
func (d Decision) Allowed() bool { return d.Verdict != VerdictDenied }

// Err returns the error to give the caller for a denied call, or nil.
func (d Decision) Err() error { return d.err }

// Rule describes one entry of the policy table, for documentation and for
// the doctor command.
type Rule struct {
	// Method is a method name ("Runtime.enable") or a whole domain
	// ("Debugger.*").
	Method string
	// Condition says when the rule applies; empty means always.
	Condition string
	// Grant is the grant that lets the call through; zero means the call
	// is banned outright.
	Grant GrantKind
	// Reason says why.
	Reason string
}

type rule struct {
	Rule
	when func(a *callArgs, c CallInfo) bool // nil: always
}

// callArgs holds the parameters the rules look at. Field names match the
// protocol exactly; decoding is case-sensitive and rejects duplicate names,
// so a parameter cannot be smuggled past the check under a variant spelling.
type callArgs struct {
	Expression           string `json:"expression"`
	FunctionDeclaration  string `json:"functionDeclaration"`
	Source               string `json:"source"`
	ContextID            int64  `json:"contextId"`
	UniqueContextID      string `json:"uniqueContextId"`
	ObjectID             string `json:"objectId"`
	ExecutionContextID   int64  `json:"executionContextId"`
	ExecutionContextName string `json:"executionContextName"`
	WorldName            string `json:"worldName"`
	Enabled              *bool  `json:"enabled"`
	Flatten              *bool  `json:"flatten"`

	validate WorldValidator // the policy's validator, nil if none
}

// ours reports whether the context or world a call names belongs to us. Without
// a validator every named context or non-empty world counts as ours; see the
// limits noted at WorldValidator.
func (a *callArgs) ours(c CallInfo, contextID int64, uniqueContextID, worldName string) bool {
	if a.validate == nil {
		return true
	}
	return a.validate(WorldCheck{
		SessionID: c.SessionID, Method: c.Method,
		ContextID: contextID, UniqueContextID: uniqueContextID, WorldName: worldName,
	})
}

// WorldCheck describes the execution context or world that a call names, for
// a WorldValidator.
type WorldCheck struct {
	SessionID       string
	Method          string
	ContextID       int64  // contextId or executionContextId; 0 when absent
	UniqueContextID string // uniqueContextId; empty when absent
	WorldName       string // worldName or executionContextName; empty when absent
}

// WorldValidator reports whether the context or world in a WorldCheck is one
// of our isolated worlds.
//
// Without a validator the policy has a known limit: it can tell that a call
// names some context or world, but not whose. So Runtime.evaluate,
// Runtime.callFunctionOn and DOM.resolveNode with any non-zero context id, and
// Runtime.addBinding and Page.addScriptToEvaluateOnNewDocument with any
// non-empty world name, are taken to target an isolated world. (A non-empty
// world name can never be the page's main world, whose name is empty; a
// context id can be.) The isolated-world registry closes that gap by setting a
// validator: a call naming a context it does not know is then treated as a
// main-world call (it needs GrantMainWorld), and an init script or binding
// for an unknown world is refused. A callFunctionOn that names only an
// objectId cannot be checked this way; the object's origin decides its world.
type WorldValidator func(WorldCheck) bool

// scriptParam maps the methods that carry script text to that parameter.
var scriptParam = map[string]func(a *callArgs) string{
	"Runtime.evaluate":                      func(a *callArgs) string { return a.Expression },
	"Runtime.callFunctionOn":                func(a *callArgs) string { return a.FunctionDeclaration },
	"Page.addScriptToEvaluateOnNewDocument": func(a *callArgs) string { return a.Source },
}

// sourceURLMarker matches the magic comments that give a script a name in
// stack traces: //# sourceURL=…, //@ sourceURL=… and the /*# … */ form. V8
// accepts any JavaScript whitespace between the marker and the name (tab, VT,
// FF, space, NBSP, U+FEFF and every Unicode Zs space), so all of it is matched
// here; newlines are matched too, which only errs toward refusing.
var sourceURLMarker = regexp.MustCompile(`(?://|/\*)[#@][\s\x{000B}\x{00A0}\x{FEFF}\p{Zs}]*sourceURL[\s\x{000B}\x{00A0}\x{FEFF}\p{Zs}]*=`)

func isWorker(targetType string) bool {
	return strings.Contains(targetType, "worker") || strings.Contains(targetType, "worklet")
}

const (
	reasonMainWorld = "without an execution context it runs in the page's main world, where page scripts can observe it"
	reasonIdentity  = "only the stealth layer may change identity, so every value a page sees stays coherent"
	reasonFlat      = "this client only supports flat sessions (flatten:true)"
	reasonDebug     = "for tests and the dashboard only"
)

func ban(method, reason string) rule {
	return rule{Rule: Rule{Method: method, Reason: reason}}
}

func banWhen(method, cond, reason string, when func(*callArgs, CallInfo) bool) rule {
	return rule{Rule: Rule{Method: method, Condition: cond, Reason: reason}, when: when}
}

func needs(kind GrantKind, method, reason string) rule {
	return rule{Rule: Rule{Method: method, Grant: kind, Reason: reason}}
}

func needsWhen(kind GrantKind, method, cond, reason string, when func(*callArgs, CallInfo) bool) rule {
	return rule{Rule: Rule{Method: method, Grant: kind, Condition: cond, Reason: reason}, when: when}
}

func notTrue(b *bool) bool { return b == nil || !*b }

// table is the policy. Keep it in step with the stealth leak catalogue.
var table = []rule{
	// Banned outright: detectable, and never needed.
	ban("Runtime.enable", "while it is on, Chrome serializes console arguments, which runs Error.prepareStackTrace and reads error.name again; anti-bot scripts check for exactly that"),
	ban("Console.enable", "the legacy console domain has the same serialization leak as Runtime.enable"),
	ban("Debugger.*", "an attached debugger makes `debugger;` traps pause and changes script-parse timing"),
	ban("Profiler.*", "profiling changes timing and script compilation"),
	ban("HeapProfiler.*", "heap profiling changes timing and memory behavior"),
	ban("DOMDebugger.*", "breakpoints need the debugger and change timing"),
	ban("EventBreakpoints.*", "breakpoints need the debugger and change timing"),
	ban("Runtime.setAsyncCallStackDepth", "it only matters with the debugger and changes how stacks are captured"),
	ban("Runtime.setCustomObjectFormatterEnabled", "custom object formatters let a page detect an attached inspector"),
	ban("Runtime.compileScript", "it compiles a named script in the page's main world; use isolated-world evaluation"),
	ban("Runtime.runScript", "it runs a compiled script in the page's main world; use isolated-world evaluation"),
	ban("Page.setBypassCSP", "pages can detect that their Content-Security-Policy is bypassed"),
	ban("Page.addScriptToEvaluateOnLoad", "deprecated, and it runs in the page's main world"),
	ban("Target.exposeDevToolsProtocol", "it puts a protocol binding on the page's window"),
	ban("Target.sendMessageToTarget", "its message string carries a whole protocol message the policy cannot inspect; this client only uses flat sessions"),
	ban("Network.setCacheDisabled", "a disabled cache changes timing and caching behavior that pages can measure"),
	ban("Network.setAttachDebugStack", "it captures a JavaScript stack for every request, which changes timing"),

	// Banned with certain parameters.
	banWhen("Emulation.setAutomationOverride", "enabled is true",
		"it sets navigator.webdriver to true",
		func(a *callArgs, _ CallInfo) bool { return a.Enabled != nil && *a.Enabled }),
	banWhen("Page.addScriptToEvaluateOnNewDocument", "worldName is empty (or not one of our worlds, once a validator is set)",
		"without worldName the script runs in the page's main world, where page scripts can see what it changes",
		func(a *callArgs, c CallInfo) bool { return a.WorldName == "" || !a.ours(c, 0, "", a.WorldName) }),
	banWhen("Runtime.addBinding", "executionContextName is empty, executionContextId is set, or the world is not ours",
		"without executionContextName the binding becomes a global function on the page's window",
		func(a *callArgs, c CallInfo) bool {
			return a.ExecutionContextName == "" || a.ExecutionContextID != 0 || !a.ours(c, 0, "", a.ExecutionContextName)
		}),
	banWhen("Target.setAutoAttach", "flatten is not true", reasonFlat,
		func(a *callArgs, _ CallInfo) bool { return notTrue(a.Flatten) }),
	banWhen("Target.attachToTarget", "flatten is not true", reasonFlat,
		func(a *callArgs, _ CallInfo) bool { return notTrue(a.Flatten) }),

	// Main-world access: only with GrantMainWorld, and never in strict mode.
	// Any named context counts as isolated until a WorldValidator is set
	// (see WorldValidator for this limit).
	needsWhen(GrantMainWorld, "Runtime.evaluate", "no contextId or uniqueContextId (or not ours), or a worker session", reasonMainWorld,
		func(a *callArgs, c CallInfo) bool {
			return isWorker(c.TargetType) || (a.ContextID == 0 && a.UniqueContextID == "") ||
				!a.ours(c, a.ContextID, a.UniqueContextID, "")
		}),
	needsWhen(GrantMainWorld, "Runtime.callFunctionOn", "no objectId, executionContextId or uniqueContextId (or not ours), or a worker session", reasonMainWorld,
		func(a *callArgs, c CallInfo) bool {
			if isWorker(c.TargetType) {
				return true
			}
			if a.ObjectID != "" {
				return false
			}
			return (a.ExecutionContextID == 0 && a.UniqueContextID == "") || !a.ours(c, a.ExecutionContextID, a.UniqueContextID, "")
		}),
	needsWhen(GrantMainWorld, "DOM.resolveNode", "no executionContextId (or not ours)",
		"without executionContextId the returned handle belongs to the page's main world",
		func(a *callArgs, c CallInfo) bool {
			return a.ExecutionContextID == 0 || !a.ours(c, a.ExecutionContextID, "", "")
		}),
	needs(GrantMainWorld, "Animation.resolveAnimation",
		"it returns a handle to an object in the page's main world"),

	// Identity overrides: only the stealth layer.
	needs(GrantFingerprint, "Network.setUserAgentOverride", reasonIdentity),
	needs(GrantFingerprint, "Emulation.setUserAgentOverride", reasonIdentity),
	needs(GrantFingerprint, "Emulation.setDeviceMetricsOverride", reasonIdentity),
	needs(GrantFingerprint, "Emulation.setTimezoneOverride", reasonIdentity),
	needs(GrantFingerprint, "Emulation.setLocaleOverride", reasonIdentity),
	needs(GrantFingerprint, "Emulation.setGeolocationOverride", reasonIdentity),
	needs(GrantFingerprint, "Emulation.setHardwareConcurrencyOverride", reasonIdentity),
	needs(GrantFingerprint, "Emulation.setTouchEmulationEnabled", reasonIdentity),
	needs(GrantFingerprint, "Emulation.updateScreen", reasonIdentity),
	needs(GrantFingerprint, "Emulation.setNavigatorOverrides", reasonIdentity),
	needs(GrantFingerprint, "Emulation.setVisibleSize", reasonIdentity),
	// Deprecated aliases that Chrome still dispatches.
	needs(GrantFingerprint, "Page.setDeviceMetricsOverride", reasonIdentity),
	needs(GrantFingerprint, "Page.setGeolocationOverride", reasonIdentity),
	needs(GrantFingerprint, "Page.setTouchEmulationEnabled", reasonIdentity),
	needs(GrantFingerprint, "Page.setDeviceOrientationOverride", reasonIdentity),

	// Debug only.
	needs(GrantDebug, "Overlay.*", reasonDebug),
	needs(GrantDebug, "Browser.crash", reasonDebug),
	needs(GrantDebug, "Browser.crashGpuProcess", reasonDebug),
	needs(GrantDebug, "Page.crash", reasonDebug),
}

var (
	exactRules  = map[string]*rule{}
	domainRules = map[string]*rule{}
)

func init() {
	for i := range table {
		r := &table[i]
		if d, ok := strings.CutSuffix(r.Method, ".*"); ok {
			domainRules[d] = r
		} else {
			exactRules[r.Method] = r
		}
	}
}

func lookupRule(method string) *rule {
	if r := exactRules[method]; r != nil {
		return r
	}
	if d, _, ok := strings.Cut(method, "."); ok {
		return domainRules[d]
	}
	return nil
}

// Rules returns a copy of the policy table.
func Rules() []Rule {
	out := make([]Rule, len(table))
	for i, r := range table {
		out[i] = r.Rule
	}
	return out
}

// Policy decides which calls may be sent. It is safe for concurrent use; the
// mode can change while calls are in flight.
type Policy struct {
	mode      atomic.Uint32
	validator atomic.Pointer[WorldValidator]
}

// NewPolicy returns a policy enforcing mode.
func NewPolicy(mode Mode) *Policy {
	p := &Policy{}
	p.SetMode(mode)
	return p
}

// Mode returns the current mode.
func (p *Policy) Mode() Mode { return Mode(p.mode.Load()) }

// SetMode changes the mode for calls checked from now on.
func (p *Policy) SetMode(m Mode) { p.mode.Store(uint32(m)) }

// SetWorldValidator installs v, consulted for every call that names an
// execution context or world (see WorldValidator). Nil removes it.
func (p *Policy) SetWorldValidator(v WorldValidator) {
	if v == nil {
		p.validator.Store(nil)
		return
	}
	p.validator.Store(&v)
}

// Check decides whether the call may be sent. It never writes anything; the
// caller acts on the decision.
func (p *Policy) Check(ctx context.Context, c CallInfo) Decision {
	mode := p.Mode()
	r := lookupRule(c.Method)
	script, hasScript := scriptParam[c.Method]

	var a callArgs
	if hasScript || (r != nil && r.when != nil) {
		if len(c.Params) > 0 {
			if err := jsonv2.Unmarshal(c.Params, &a, jsonv2.AllowInvalidUTF8(true)); err != nil {
				return violation(mode, c.Method, "params", "its parameters could not be checked ("+err.Error()+")", "")
			}
		}
	}
	if v := p.validator.Load(); v != nil {
		a.validate = *v
	}
	if hasScript && sourceURLMarker.MatchString(script(&a)) {
		return violation(mode, c.Method, "script-hygiene",
			"the script carries a sourceURL comment, which names it in stack traces that page code can read", "")
	}
	if r == nil || (r.when != nil && !r.when(&a, c)) {
		return Decision{Verdict: VerdictAllowed}
	}
	if r.Grant == 0 {
		return violation(mode, c.Method, r.Method, r.Reason, "")
	}
	g, ok := grantFor(ctx, r.Grant)
	if !ok || strings.TrimSpace(g.Reason) == "" {
		return violation(mode, c.Method, r.Method, r.Reason,
			fmt.Sprintf("%s was refused: it needs an explicit %s grant (%s)", c.Method, r.Grant, r.Reason))
	}
	if r.Grant == GrantMainWorld && mode == ModeStrict {
		return Decision{
			Verdict: VerdictDenied, Rule: r.Method, Reason: r.Reason,
			err: action.Wrap(ErrPolicyDenied, CodeMainWorldRefused,
				c.Method+" needs the page's main world, which the strict stealth level refuses",
				"Use world=isolated, or create the session with stealth=standard."),
		}
	}
	return Decision{
		Verdict: VerdictGranted, Rule: r.Method, Reason: r.Reason,
		Grant: &g, Detectable: r.Grant == GrantMainWorld,
	}
}

// violation turns a broken rule into a decision: a warning in ModeOff, a
// denial otherwise. msg overrides the default error message.
func violation(mode Mode, method, ruleName, reason, msg string) Decision {
	if mode == ModeOff {
		return Decision{Verdict: VerdictWarned, Rule: ruleName, Reason: reason, Detectable: true}
	}
	if msg == "" {
		msg = fmt.Sprintf("%s is not sent by Reya Browser because pages can detect it (%s)", method, reason)
	}
	return Decision{
		Verdict: VerdictDenied, Rule: ruleName, Reason: reason,
		err: action.Wrap(ErrPolicyDenied, CodePolicyDenied, msg,
			"Run scripts through the isolated-world helpers. If this reached an agent, it is a bug in Reya Browser; please report it."),
	}
}

// MarshalText implements encoding.TextMarshaler.
func (m Mode) MarshalText() ([]byte, error) { return []byte(m.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler using ParseMode.
func (m *Mode) UnmarshalText(b []byte) error {
	v, err := ParseMode(string(b))
	if err != nil {
		return err
	}
	*m = v
	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (v Verdict) MarshalText() ([]byte, error) { return []byte(v.String()), nil }

// The debug-mode methods. They are named only here, so that no other package
// spells a banned method (the repository lint enforces that).
const (
	methodRuntimeEnable               = "Runtime.enable"
	methodRuntimeDisable              = "Runtime.disable"
	methodDebuggerAsyncCallStackDepth = "Debugger.setAsyncCallStackDepth"
)

// EnableDebugDomains turns on what full console, exception and async-stack
// capture need: Runtime.enable and, when asyncStackDepth is positive,
// Debugger.setAsyncCallStackDepth{maxDepth: asyncStackDepth}.
//
// It never enables the Debugger domain, so a page's debugger statement,
// breakpoints and pause-on-exception stay inert: with no debugger agent
// enabled on the target nothing can pause it, and nobody would resume it.
// Async stacks do not need the Debugger domain: Chrome accepts
// setAsyncCallStackDepth while Runtime is enabled on the session (that is
// how its experimental Runtime alias of the command works), and collects
// async stacks for promises and scheduled tasks from then on.
//
// Pages can detect these calls, so this is the sanctioned path for an
// opt-in debug mode, and it only works when the connection's policy mode is
// ModeOff (the session is stealth-degraded). In any other mode it sends
// nothing and returns a CDP_POLICY_DENIED error. Each call is still audited,
// and reported as warned and detectable.
func (s *Session) EnableDebugDomains(ctx context.Context, asyncStackDepth int) error {
	if err := s.requireOff("EnableDebugDomains"); err != nil {
		return err
	}
	if err := s.Call(ctx, methodRuntimeEnable, nil, nil); err != nil {
		return err
	}
	if asyncStackDepth <= 0 {
		return nil
	}
	if err := s.Call(ctx, methodDebuggerAsyncCallStackDepth, map[string]int{"maxDepth": asyncStackDepth}, nil); err != nil {
		return err
	}
	s.asyncStacks.Store(true)
	return nil
}

// DisableDebugDomains undoes EnableDebugDomains: it sets the async stack
// depth back to 0 if EnableDebugDomains raised it (Runtime.disable alone
// would leave Chrome collecting async stacks), then sends Runtime.disable.
// Like EnableDebugDomains, it only works in ModeOff.
func (s *Session) DisableDebugDomains(ctx context.Context) error {
	if err := s.requireOff("DisableDebugDomains"); err != nil {
		return err
	}
	if s.asyncStacks.Swap(false) {
		if err := s.Call(ctx, methodDebuggerAsyncCallStackDepth, map[string]int{"maxDepth": 0}, nil); err != nil {
			s.asyncStacks.Store(true)
			return err
		}
	}
	return s.Call(ctx, methodRuntimeDisable, nil, nil)
}

func (s *Session) requireOff(what string) error {
	if mode := s.conn.policy.Mode(); mode != ModeOff {
		return action.Wrap(ErrPolicyDenied, CodePolicyDenied,
			fmt.Sprintf("%s needs stealth=off; the session runs at %s", what, mode),
			"Create the session with stealth=off to capture the full console; pages can detect it.")
	}
	return nil
}
