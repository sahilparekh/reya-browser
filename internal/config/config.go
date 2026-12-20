package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/stealth/proxy"
	"github.com/sahilparekh/reya-browser/internal/webhook"
)

// Config is the effective configuration. Every leaf field has a dotted key (its TOML path, e.g.
// "sessions.max") and an environment variable REYA_BROWSER_<KEY> with dots turned into
// underscores (e.g. REYA_BROWSER_SESSIONS_MAX).
type Config struct {
	Server    Server    `toml:"server"`
	Sessions  Sessions  `toml:"sessions"`
	Browser   Browser   `toml:"browser"`
	Display   Display   `toml:"display"`
	Policy    Policy    `toml:"policy"`
	HITL      HITL      `toml:"hitl"`
	Uploads   Uploads   `toml:"uploads"`
	Downloads Downloads `toml:"downloads"`
	Network   Network   `toml:"network"`
	Secrets   Secrets   `toml:"secrets"`
	MCP       MCP       `toml:"mcp"`
	Update    Update    `toml:"update"`
	Webhooks  Webhooks  `toml:"webhooks"`
	Stealth   Stealth   `toml:"stealth"`
	Input     Input     `toml:"input"`
	Proxy     Proxy     `toml:"proxy"`
	Pace      Pace      `toml:"pace"`
	Geo       Geo       `toml:"geo"`
	Shots     Shots     `toml:"screenshot"`
	Walls     Walls     `toml:"walls"`
	Dashboard Dashboard `toml:"dashboard"`
	Live      Live      `toml:"live"`
	Record    Record    `toml:"record"`
	Pool      Pool      `toml:"pool"`
	Cluster   Cluster   `toml:"cluster"`
}

// Server configures the local API listener of the background service (`reya-browser daemon`).
type Server struct {
	// Port is the TCP port on Bind; 0 picks a free port.
	Port int `toml:"port"`
	// Bind is the TCP listen address. Anything but loopback is refused unless allow_remote is
	// true and both tokens are set explicitly (see allow_remote).
	Bind string `toml:"bind"`
	// AllowRemote lets the service listen on a non-loopback bind address. The API drives a
	// browser that holds your sign-ins, so anyone who reaches it with the agent token can act as
	// you: turn it on only behind a network you trust, with api_token (or api_token_file) and
	// operator_token (or operator_token_file) set explicitly; the configuration is refused
	// otherwise. Without it a non-loopback bind is refused.
	AllowRemote bool `toml:"allow_remote"`
	// Socket is the path of the API's Unix socket; empty means rb.sock in the private run
	// directory. Its file mode (0600, in a 0700 directory) is what guards it, so a request on
	// it may carry any Host; it still needs a token.
	Socket string `toml:"socket"`
	// AllowedHosts are extra Host header values accepted besides loopback names on TCP.
	AllowedHosts []string `toml:"allowed_hosts"`
	// AllowedOrigins are the browser origins (scheme://host[:port]) whose requests are served.
	// Requests that carry any other Origin are refused; empty serves programs only.
	AllowedOrigins []string `toml:"allowed_origins"`
	// IdleExit stops the service after this long without sessions or clients; 0 never stops.
	IdleExit Duration `toml:"idle_exit"`
	// APIToken is the agent token: it authorises tool calls. Empty means the token in
	// api_token_file. It is never printed.
	APIToken Secret `toml:"api_token" env:"REYA_BROWSER_API_TOKEN"`
	// APITokenFile holds the agent token (one line, mode 0600); empty means api-token in the
	// private data directory, generated on first start.
	APITokenFile string `toml:"api_token_file"`
	// OperatorToken authorises the operator routes (handing secrets over, forced closes,
	// stopping the service); agents never get it. Empty means the token in operator_token_file.
	// It is never printed.
	OperatorToken Secret `toml:"operator_token" env:"REYA_BROWSER_OPERATOR_TOKEN"`
	// OperatorTokenFile holds the operator token (one line, mode 0600); empty means
	// operator-token in the private data directory, generated on first start.
	OperatorTokenFile string `toml:"operator_token_file"`
	// TLSCert and TLSKey are PEM files (absolute paths) of a certificate and its private key:
	// with both set the TCP listener speaks HTTPS only (TLS 1.2 or later). A listener that is
	// not loopback needs them, unless insecure_remote is true. The files are read again when
	// they change, so a renewed certificate needs no restart.
	TLSCert string `toml:"tls_cert"`
	TLSKey  string `toml:"tls_key"`
	// InsecureRemote lets a non-loopback listener serve plain HTTP: tokens and API keys then
	// cross the network unencrypted. Only for a network you trust end to end (a container
	// network published on the host's loopback); the service warns at every start.
	InsecureRemote bool `toml:"insecure_remote"`
	// TrustedProxies are the addresses or networks (CIDR) of reverse proxies whose
	// X-Forwarded-For and X-Forwarded-Proto headers are believed. A request from any other
	// peer that carries forwarding headers counts as remote, and its headers are ignored.
	TrustedProxies []string `toml:"trusted_proxies"`
	// AgentTokenRemote accepts the agent token from other machines too. Without it the agent
	// token works only on this machine (loopback and the Unix socket), and remote agents need
	// an API key (`reya-browser key create`).
	AgentTokenRemote bool `toml:"agent_token_remote"`
	// OperatorRemote accepts the operator token from other machines. Without it operator
	// routes (secrets, takeover, recordings, metrics, webhooks, stopping) answer only on this
	// machine.
	OperatorRemote bool `toml:"operator_remote"`
	// KeyRate is an API key's default request budget per minute (a key may set its own).
	KeyRate int `toml:"key_rate"`
}

// MinTokenLen is the shortest API token the service accepts.
const MinTokenLen = 16

// maxSocketPath is the longest Unix socket path every supported system takes.
const maxSocketPath = 103

// remoteProblem is the rule for listening beyond this machine, in one place for Validate and
// CheckListen: a non-loopback bind needs allow_remote and both tokens set explicitly, each by
// value or by file. It returns what is missing, or "".
func (s Server) remoteProblem() string {
	if isLoopback(s.Bind) {
		return ""
	}
	agent := s.APIToken.Reveal() != "" || s.APITokenFile != ""
	operator := s.OperatorToken.Reveal() != "" || s.OperatorTokenFile != ""
	switch {
	case !s.AllowRemote:
		return fmt.Sprintf("%q is reachable from other machines; the service listens there only with server.allow_remote = true", s.Bind)
	case !agent || !operator:
		return fmt.Sprintf("%q is reachable from other machines; set server.api_token (or api_token_file) and server.operator_token (or operator_token_file) explicitly first", s.Bind)
	}
	return ""
}

// CheckListen applies the rules the service checks before it listens: the remote-bind rule
// (also part of Validate), and token values that are long enough and differ.
func (s Server) CheckListen() error {
	var errs []error
	bad := func(key, format string, args ...any) {
		errs = append(errs, &ValueError{Key: key, Problem: fmt.Sprintf(format, args...)})
	}
	if p := s.remoteProblem(); p != "" {
		bad("server.bind", "%s", p)
	}
	for _, t := range []struct {
		key string
		v   Secret
	}{{"server.api_token", s.APIToken}, {"server.operator_token", s.OperatorToken}} {
		if v := t.v.Reveal(); v != "" && len(v) < MinTokenLen {
			bad(t.key, "is shorter than %d characters", MinTokenLen)
		}
	}
	if a := s.APIToken.Reveal(); a != "" && a == s.OperatorToken.Reveal() {
		bad("server.operator_token", "must differ from server.api_token")
	}
	return errors.Join(errs...)
}

// Sessions configures browser sessions.
type Sessions struct {
	// Max is the number of sessions that may run at once.
	Max int `toml:"max"`
	// IdleTimeout closes a session after this long without calls; 0 never closes it.
	IdleTimeout Duration `toml:"idle_timeout"`
	// Engine is the default browser engine. Only chrome is available in this build.
	Engine string `toml:"engine"`
	// EvictAfter is how long a session must have been idle before it may be closed to make room
	// for a new one when the limit is reached.
	EvictAfter Duration `toml:"evict_after"`
	// LeaseTTL is how long a session stays reserved for its agent without a call.
	LeaseTTL Duration `toml:"lease_ttl"`
	// PrivateReads refuses reads (snapshots, network logs) of a session leased to another live
	// agent.
	PrivateReads bool `toml:"private_reads"`
	// AgentForce lets agents force the release of another agent's live lease. Meant for
	// single-user setups; by default only a person may.
	AgentForce bool `toml:"agent_force"`
}

// Policy configures automatic behavior on pages.
type Policy struct {
	// PauseOnCaptcha is kept so existing files still load; it has no effect. walls.on_detect
	// decides whether a CAPTCHA or bot check pauses the session for a person.
	PauseOnCaptcha bool `toml:"pause_on_captcha"`
	// Dialog is how JavaScript dialogs are answered automatically.
	Dialog DialogPolicy `toml:"dialog"`
}

// DialogPolicy is the answer per JavaScript dialog type: accept or dismiss at once, or ask, which
// holds the dialog for the agent (a notice tells it) until AskTimeout, then dismisses it.
type DialogPolicy struct {
	Alert        string   `toml:"alert"`
	Confirm      string   `toml:"confirm"`
	Prompt       string   `toml:"prompt"`
	BeforeUnload string   `toml:"beforeunload"`
	AskTimeout   Duration `toml:"ask_timeout"`
}

// HITL configures human-in-the-loop behavior.
type HITL struct {
	// AgentReadsWhilePaused lets read-only tools run while a human is in control.
	AgentReadsWhilePaused bool `toml:"agent_reads_while_paused"`
	// LoginPrivate hides the page from agents while a person signs in (human login, and
	// `reya-browser login`): they learn only that the sign-in ended.
	LoginPrivate bool `toml:"login_private"`
	// MaxPause bounds a pause (0: no bound). After it an agent's own pause is lifted; any
	// other pause stays, and the session may then be closed by the idle policy like one that
	// nobody uses.
	MaxPause Duration `toml:"max_pause"`
}

// Browser configures the browser windows of sessions.
type Browser struct {
	// Headless is auto (a visible window when a display exists, none otherwise), true or false.
	// A session may override it when it is created.
	Headless string `toml:"headless" env:"REYA_BROWSER_HEADLESS"`
	// RaiseWindow lets an action bring a headed session's browser window in front of other
	// applications. Off by default: a background tab is made active only while its window
	// already has the focus; otherwise the action fails with TAB_HIDDEN and says how to bring
	// it forward (no browser call can switch tabs in a window behind another app without
	// raising it). Headless sessions have no window to raise and always activate.
	RaiseWindow bool `toml:"raise_window"`
	// Source is where the browser comes from: auto (an installed Chrome or Chromium, else a
	// Chrome for Testing build already in the cache), system (installed browsers only) or cft
	// (Chrome for Testing from the cache only; `reya-browser browser install` puts one there).
	Source string `toml:"source"`
	// AutoInstall lets a session start download Chrome for Testing when no usable browser is
	// found. Off by default: nothing is downloaded unless you run `reya-browser browser install`.
	AutoInstall bool `toml:"auto_install"`
}

// HeadlessFor reports whether sessions start without a window, given whether a display exists.
func (b Browser) HeadlessFor(display bool) bool {
	switch strings.ToLower(strings.TrimSpace(b.Headless)) {
	case "true":
		return true
	case "false":
		return false
	}
	return !display
}

// Display configures the screen headed browsers open their windows on. It matters on Linux;
// macOS always has a display.
type Display struct {
	// Mode is auto (the default: the desktop's display when there is one; otherwise, for a headed
	// session, a virtual display (Xvfb) when Xvfb is installed, and a clear error naming the
	// package to install when it is not: a headed session never quietly starts headless),
	// native (the desktop's display only), virtual (always a virtual display, even on a desktop;
	// with browser.headless auto, sessions then open windows) or off (the environment is used as
	// it is). DISPLAY or WAYLAND_DISPLAY counts only when its socket answers.
	Mode string `toml:"mode"`
	// Size is the size of a virtual display, WIDTHxHEIGHT, or auto (the default): the screen of
	// the persona of the session that needs it (1920x1080 without one), so the screen pages see,
	// the window and the display agree; sessions whose personas have other screens get displays
	// of their own. With a fixed size, a session whose persona's screen differs gets a notice,
	// pages see the display's size, and a larger window is shrunk to fit.
	Size string `toml:"size"`
	// Depth is the colour depth of a virtual display: 24 (the default) or 30.
	Depth int `toml:"depth"`
	// Share lets sessions use the same virtual display (the default); it stops when the last of
	// them ends. Off gives every session a virtual display of its own.
	Share bool `toml:"share"`
}

// FixedSize returns display.size as a width and a height, or ok false for auto.
func (d Display) FixedSize() (width, height int, ok bool) {
	w, h, cut := strings.Cut(strings.ToLower(strings.TrimSpace(d.Size)), "x")
	if !cut {
		return 0, 0, false
	}
	wi, err1 := strconv.Atoi(w)
	hi, err2 := strconv.Atoi(h)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return wi, hi, true
}

// Uploads limits which files pages may receive.
type Uploads struct {
	// AllowedRoots are directories (a leading ~ means the home directory) files may be uploaded
	// from, besides each session's own upload folder and its own download folder (the download
	// folder only while the session has typed no secret and its profile carries no sites a secret
	// reached, with secrets.eval_guard = site). Files in the data directory, in other sessions'
	// download folders and in the application's other folders are refused even inside these.
	AllowedRoots []string `toml:"allowed_roots"`
}

// Downloads configures where downloads are saved.
type Downloads struct {
	// Dir is the downloads root; each session gets a subdirectory.
	Dir string `toml:"dir"`
}

// Network configures network capture.
type Network struct {
	// BodyPolicy decides which response bodies are kept as soon as a request finishes: auto
	// (documents, API calls and other text of at most 1 MiB, fetched as soon as they finish;
	// that cap is fixed), all (up to body_max_mb), or none. Bodies not kept can still be fetched
	// on demand while the browser holds them.
	BodyPolicy string `toml:"body_policy"`
	// MaxEntries caps the requests kept per session (100 to 50000); the oldest go first. The
	// memory for their metadata (URLs, headers) grows with it: 32 MiB per 5000 requests.
	MaxEntries int `toml:"max_entries"`
	// BodyMaxMB is the largest single body kept, in MiB; at most body_memory_mb.
	BodyMaxMB int `toml:"body_max_mb"`
	// BodyMemoryMB caps the memory used by kept bodies per session, in MiB.
	BodyMemoryMB int `toml:"body_memory_mb"`
	// RedactHeaders are extra header names whose values are hidden.
	RedactHeaders []string `toml:"redact_headers"`
	// RedactKeys are extra query, form and JSON key names whose values are hidden.
	RedactKeys []string `toml:"redact_keys"`
}

// Secrets configures where <secret>NAME</secret> placeholders get their values.
type Secrets struct {
	// Source is vault (the built-in encrypted vault), host (values handed over by the program
	// that runs reya-browser, kept in memory per session), vault+host (both; a host value shadows
	// a vault value of the same name in its session), or off (placeholders are refused).
	Source string `toml:"source"`
	// ScriptedSites is what happens when a secret is asked for on a site where the agent ran
	// script (eval) or served content it wrote (a mock or modify route). Such a site is marked;
	// the marks of a kept profile are stored beside it and outlive the session.
	//
	// auto (the default): before the first secret there, the site is cleaned and the fill is
	// answered with SECRET_SITE_CLEANED, to be retried on the fresh page. Cleaning removes every
	// mock and modify route of the session (block-only routes stay) and accepts no new one until
	// a secret is typed or the agent runs script again; replaces every tab with a frame on the
	// site by a fresh tab at the same address (new tab labels, no history, no window.name or
	// session storage; popups those tabs opened are closed); wipes the site's service workers,
	// cache storage, local storage, IndexedDB and other script-reachable storage (cookies are
	// kept), also what its frames stored while other sites framed it; and clears the browser's
	// HTTP cache. A site marked again while its fresh tabs load, or a fresh page of it that a
	// service worker still answered, makes the cleaning fail; a failed cleaning keeps the mark. When the marks say every site
	// (the sites could not be told), every site open or marked in the session is cleaned. Known
	// limits: a site that keeps its login in storage (not in cookies) may sign the user out;
	// unsaved page state on that site (half-filled forms, a POST result) is lost; script the
	// agent got stored on the site's own servers is not removed; only the site's addresses seen
	// in this browser, and its framed storage under top-level sites seen in the session or when
	// it was marked, are wiped; the HTTP cache is cleared for every site.
	//
	// refuse: secrets stay refused on a marked site (SECRET_DOCUMENT_SCRIPTED), in later sessions
	// of the profile too, until an operator clears the mark with `reya-browser profile unmark`.
	//
	// off: marks last only as long as the session, and secrets are refused on a marked site.
	ScriptedSites string `toml:"scripted_sites"`
	// EvalGuard is how long script (eval) stays refused once a secret was typed.
	//
	// site (the default): once a secret has been typed, eval, selectors that test what elements
	// hold, mock and modify routes, and copy, cut and drag of selected text are refused for the
	// rest of the session on every tab and site that has touched it: the sites it was typed on or
	// sent to (in an address, a header or a body), every site shown in a tab that held it, and
	// every tab that held it (it was typed there, or the tab showed such a site) wherever that tab
	// goes afterwards, with every tab linked to it by an opener. The session's own downloads stop
	// being upload sources. A site counts by its registrable domain (example.com covers
	// app.example.com). With a kept profile the sites are stored beside it and apply to its later
	// sessions, until an operator clears them with `reya-browser profile secret-sites`.
	//
	// document: the older, weaker rule. Eval is refused only while a tab can reach the page, or
	// the history entry, a secret was typed into, and is allowed again once the tab shows another
	// one; the session's downloads stay upload sources. It gives up protection against everything
	// the site and the window kept: a form sent with GET puts the value in the next page's
	// address, pages commonly keep what was typed in session or local storage, IndexedDB, cookies
	// or window.name (which follows the tab to other sites), or echo it back from the server, and
	// a page can write it into a download. Script on the next page, on another site the tab goes
	// to, or in a later session of a kept profile, can then read the value and return it in a
	// form masking does not recognise.
	//
	// Neither setting changes the rules for text fields in a tab a typed secret may have reached
	// (a tab that holds one, a covered tab, a tab showing a site one reached): there, under
	// both, a field holding text the tool did not put there is hidden and takes only a fill
	// that replaces its whole value, and keys, typing, appending, undo and drops that would
	// change part of it are refused.
	EvalGuard string `toml:"eval_guard"`
	// GuessLimit is how many strikes lock a secret. A strike is recorded when a secret's whole
	// value is found outside the secret's own sites (the sites it is allowed on; for a secret
	// allowed on every site, the sites it was typed on), or in the arguments of a tool call: the
	// result is withheld or the call refused, and the count is kept across sessions and restarts. At the limit the secret can no longer be typed
	// (SECRET_LOCKED) until an operator clears it with `reya-browser secret unlock NAME`. 0 turns
	// locking off (strikes are still recorded): unsafe for short secrets, whose values can be
	// found by guessing. User names and one-time codes never count.
	GuessLimit int `toml:"guess_limit"`
}

// MCP configures the MCP server.
type MCP struct {
	// Tools is "all" or a comma-separated list of tool names to expose.
	Tools string `toml:"tools"`
	// ToolPrefix is prepended to tool names for clients that don't namespace tools.
	ToolPrefix string `toml:"tool_prefix"`
	// Structured adds the JSON result envelope to each tool result as structuredContent. No tool
	// declares an output schema.
	Structured bool `toml:"structured"`
	// MaxTokens is the default cap on returned observation text.
	MaxTokens int `toml:"max_tokens"`
	// Backend is where `reya-browser mcp` runs the tools: own (a browser engine in the MCP
	// process, which ends with the client) or service (every call goes to the background
	// service, so the dashboard, live view, takeover and the operator commands reach the
	// agent's sessions).
	Backend string `toml:"backend"`
}

// Update configures update checks.
type Update struct {
	// Check enables the background service's daily check for a newer release. It only
	// notifies (in `status` and `doctor`); it never downloads or replaces anything. The check
	// is one plain HTTPS GET to GitHub that carries a User-Agent of reya-browser/<version> and
	// nothing else. REYA_BROWSER_NO_UPDATE_CHECK=1 turns it off too. One-shot commands and the
	// stdio MCP server never check.
	Check bool `toml:"check"`
	// Channel is stable (GitHub's latest release) or beta (pre-releases too), for the daily
	// check and `reya-browser update`.
	Channel string `toml:"channel"`
}

// Webhooks configures event delivery to HTTP endpoints.
type Webhooks struct {
	// URLs receive event notifications. They often embed tokens, so `reya-browser webhook list`, the
	// service's logs and its error messages show only their scheme and host. Each must be https, or http to a loopback address (any http
	// with allow_http); this is checked when the service starts. Each endpoint gets its own
	// signing secret (`reya-browser webhook secret ID`).
	URLs []string `toml:"urls" redact:"url"`
	// Events are the event types sent to every endpoint, as names or globs such as "session.*";
	// empty means the default set. Only low-volume types can be chosen (see the README); a
	// pattern that selects none of them is refused.
	Events []string `toml:"events"`
	// AllowHTTP lets endpoints use plain http to hosts that are not loopback. Deliveries are
	// signed but not encrypted then.
	AllowHTTP bool `toml:"allow_http"`
	// Timeout bounds one delivery attempt (1s to 60s).
	Timeout Duration `toml:"timeout"`
	// MaxAttempts is how often one event is tried before it is given up (1 to 20).
	MaxAttempts int `toml:"max_attempts"`
	// QueueSize bounds the events waiting per endpoint (1 to 100000); more are dropped and
	// counted.
	QueueSize int `toml:"queue_size"`
}

// Stealth configures how sessions present themselves to sites.
type Stealth struct {
	// Identity gives every session a consistent persona: language, time zone, window and screen,
	// and (without a window) the user agent of a visible browser. A saved profile keeps its
	// persona in persona.json and shows the same one at every start; a throwaway session gets
	// one of its own that is never stored. Off launches the browser as it is.
	Identity bool `toml:"identity"`
}

// Input configures how clicks, typing and scrolling reach pages.
type Input struct {
	// Mode is fast (the pointer travels on curved paths, keys are typed with a typist's rhythm;
	// a click costs a few hundred milliseconds), careful (slower, with longer hovers and, in
	// free-text fields, the odd typo corrected at once) or off (events are sent directly and
	// text is inserted in one step). A session or a single action may choose another mode.
	Mode string `toml:"mode"`
	// Speed scales every human pause: 0.5 is twice as fast, 2 half as fast. 0 uses the speed of
	// the session's persona.
	Speed float64 `toml:"speed"`
}

// Proxy configures the upstream proxy sessions connect through. Each proxied session gets its
// own forwarder on a loopback port, which authenticates to the proxy; the browser never sees
// the credentials.
type Proxy struct {
	// Default is the proxy of every session that names none and whose profile has none:
	// http://host:port, https://host:port, socks5://host:port or socks5h://host:port. Credentials
	// are never written here: name the secret that holds them in default_secret, or put
	// <secret>NAME</secret> placeholders in the URL. Empty means no proxy.
	Default string `toml:"default" redact:"proxy"`
	// DefaultSecret names the secret holding the default proxy's credentials: a basic_auth
	// secret, or one whose value is user:password. The secret's domains must include the proxy
	// (http://host:port unless it is an https proxy).
	DefaultSecret string `toml:"default_secret"`
	// Check is what happens before a proxied session starts: a request goes through the proxy,
	// and on (the default) refuses to start the session when it fails, warn starts it with a
	// notice, off skips the request.
	Check string `toml:"check"`
	// CheckURL is fetched through the proxy by that check (http or https). The default,
	// https://api.ipify.org, is an outside service run by a third party: each proxied session
	// start sends it one plain GET request through the proxy (no cookies, no credentials, no
	// page data), so it sees the proxy's exit address and the time; its answer, that address, is
	// logged. Point it at a server of your own, or set check to off, to send nothing outside.
	CheckURL string `toml:"check_url"`
}

// DefaultProxyCheckURL is proxy.check_url when the configuration sets none.
const DefaultProxyCheckURL = "https://api.ipify.org"

// Pace configures how sessions space out their requests to each site.
type Pace struct {
	// Mode is standard (the default: about 12 page loads a minute per site, with a short burst,
	// and a back-off when a site answers 429 or 503), strict (half that) or off (no pacing; a
	// site's 429 and 503 answers are still reported). A single call may ask to go slower, never
	// faster.
	Mode string `toml:"mode"`
}

// Walls configures what happens when a page turns out to be a wall that needs a person (a
// CAPTCHA or a bot check that did not clear by itself). Nothing ever solves or gets around one.
type Walls struct {
	// OnDetect is notice (the default: the agent's result says so, and a stealth.wall event is
	// published) or pause (the same, and the session is paused for a person: agents' driving
	// calls are refused until the operator resumes it with `reya-browser session resume`).
	OnDetect string `toml:"on_detect"`
}

// Geo configures how a proxied session's persona follows the proxy's country.
type Geo struct {
	// Mode is auto (the default: when a session has a proxy and personas are on, the proxy's
	// exit address is looked up in a country database, downloaded on first use into the cache
	// directory, and the persona's language and time zone follow that country unless the
	// session sets them), offline (the same, but the database is never downloaded: only a copy
	// already in the cache is used) or off.
	//
	// The exit address is the one the proxy check (proxy.check_url) answered. When it gave
	// none, a proxy.check_url of your own is asked for it through the proxy; otherwise, only in
	// auto mode and with proxy.check not off, the built-in public echo services
	// https://api.ipify.org and https://checkip.amazonaws.com (third parties, which see the
	// proxy's exit address and nothing else) are asked, in that order. In offline mode, or with
	// proxy.check off and no proxy.check_url, nothing is asked and the session says its location
	// could not be aligned.
	Mode string `toml:"mode"`
	// URL overrides where the country database comes from: an http(s) URL ({YYYY} and {MM}
	// stand for the current month), a file:// URL or an absolute path to a CSV file
	// (first_ip,last_ip,country), gzip-compressed or not. Empty means DB-IP's free
	// "IP to Country Lite" download.
	URL string `toml:"url" redact:"url"`
}

// Shots configures the screenshot tool.
type Shots struct {
	// MaxDim caps the longer side of a screenshot in pixels (the image is scaled down to fit).
	MaxDim int `toml:"max_dim"`
	// MaxBytes caps an encoded screenshot; a larger one is re-encoded at lower quality, then
	// scaled down.
	MaxBytes int `toml:"max_bytes"`
}

// Dashboard configures the web dashboard the background service serves on its loopback HTTP
// listener, for the person at this machine. It is opened with a one-time link from
// `reya-browser dashboard`; agents' tokens never open it.
type Dashboard struct {
	// Enabled serves the dashboard.
	Enabled bool `toml:"enabled"`
	// AllowRemote serves it on a listener that is not loopback (server.allow_remote). It is
	// plain HTTP: use it only behind a network you trust, or reach it through an SSH tunnel.
	AllowRemote bool `toml:"allow_remote"`
	// LoginSameSite lets the one-time sign-in link be followed from a page on the same site as
	// the dashboard (the same registrable domain and scheme, such as another port of this
	// host), not only opened directly. Links on other sites are still refused. Turn it on only
	// when every page on that site is yours.
	LoginSameSite bool `toml:"login_same_site"`
}

// Live configures the dashboard's live view of a session's tab.
type Live struct {
	// FPS caps the frames per second sent to viewers (1..30).
	FPS int `toml:"fps"`
	// Quality is the JPEG quality of frames (10..95).
	Quality int `toml:"quality"`
	// MaxWidth and MaxHeight bound the size of frames in pixels.
	MaxWidth  int `toml:"max_width"`
	MaxHeight int `toml:"max_height"`
	// MaxViewers bounds the live viewers of one session (1..20).
	MaxViewers int `toml:"max_viewers"`
	// PrivateTakeover hides the page from agents while a person who took a session over in the
	// live view works in it (no snapshots, reads or screenshots until it is handed back).
	PrivateTakeover bool `toml:"private_takeover"`
}

// Record configures the action log: one entry per agent command in each session (arguments,
// result summary, timing, tab, addresses before and after, and how each target element can be
// found again), kept under <data>/recordings and exported as a trace archive. Everything stored
// is masked like the agent channel.
type Record struct {
	// Enabled keeps the action log.
	Enabled bool `toml:"enabled"`
	// Visual chooses what a recording shows of the page: off, screenshots (the Thumbs
	// screenshots), dom (a DOM recording of each tab that the dashboard replays) or both. Empty
	// follows Thumbs: screenshots when Thumbs is after or both, otherwise off (see VisualMode).
	// With screenshots or both, Thumbs off means after. Both are off by default.
	Visual string `toml:"visual"`
	// Thumbs takes small masked screenshots: off, after (each page action) or both (before
	// and after). Each costs one masked screenshot on the action's path, so it is off by default.
	Thumbs string `toml:"thumbs"`
	// DOMRateKB bounds a session's DOM recording in KiB of events per second, averaged over a
	// burst of sixteen seconds; what is over it is dropped with a marker (16..65536).
	DOMRateKB int `toml:"dom_rate_kb"`
	// DOMMaxMB caps a session's compressed DOM recording; recording stops there (1..65536).
	DOMMaxMB int `toml:"dom_max_mb"`
	// Locators records, for each element an action targets, the ways a later run could find it
	// again (test id, label, text, CSS path, XPath …). It costs one call in our isolated world
	// per targeted action.
	Locators bool `toml:"locators"`
	// RetentionDays removes recordings this many days after their last write; 0 keeps them.
	RetentionDays int `toml:"retention_days"`
	// MaxSessionMB caps one session's log and screenshots; later commands are not logged.
	MaxSessionMB int `toml:"max_session_mb"`
	// ExportMaxMB caps a trace archive.
	ExportMaxMB int `toml:"export_max_mb"`
	// KeepNetwork saves the session's network log beside its recording when the session ends,
	// so a later trace export includes it: off, meta (requests, headers, timings) or bodies
	// (also text bodies, within the network layer's limits). It is masked and redacted like a
	// HAR export.
	KeepNetwork string `toml:"keep_network"`
	// ReplayTimeoutMS is how long a replay step waits for its element to be found and for the
	// address it expects afterwards (500..120000).
	ReplayTimeoutMS int `toml:"replay_timeout_ms"`
	// ReplayMaxSteps is the most steps a replay script may have (1..1000).
	ReplayMaxSteps int `toml:"replay_max_steps"`
}

// VisualMode is record.visual resolved: off, screenshots, dom or both (an empty Visual follows
// Thumbs). It also works on a configuration that was not validated.
func (r Record) VisualMode() string {
	switch r.Visual {
	case "off", "screenshots", "dom", "both":
		return r.Visual
	}
	if r.Thumbs == "after" || r.Thumbs == "both" {
		return "screenshots"
	}
	return "off"
}

// ThumbsMode is which screenshots to take: off, after or both, as record.visual allows.
func (r Record) ThumbsMode() string {
	switch r.VisualMode() {
	case "screenshots", "both":
		if r.Thumbs == "both" {
			return "both"
		}
		return "after"
	}
	return "off"
}

// DOM reports whether sessions record their DOM by default.
func (r Record) DOM() bool { v := r.VisualMode(); return v == "dom" || v == "both" }

// MaxNetworkEntries is the largest network.max_entries.
const MaxNetworkEntries = 50_000

// MaxToolPrefix is the longest mcp.tool_prefix: MCP clients take tool names of at most 64
// characters, and the prefix must leave room for every tool name.
const MaxToolPrefix = 48

// toolNameChars are the characters MCP clients accept in a tool name.
const toolNameChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-"

// clipValue shortens a value quoted in an error.
func clipValue(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// MaxObservationTokens is the hard cap for mcp.max_tokens.
const MaxObservationTokens = 20000

// Default returns the built-in defaults. Paths that depend on the data directory use d.
func Default(d Dirs) Config {
	return Config{
		Server: Server{Port: 9333, Bind: "127.0.0.1", AllowedHosts: []string{}, AllowedOrigins: []string{}, TrustedProxies: []string{},
			KeyRate: 600},
		Sessions: Sessions{
			Max:         4,
			IdleTimeout: Duration(30 * time.Minute),
			Engine:      "chrome",
			EvictAfter:  Duration(2 * time.Minute),
			LeaseTTL:    Duration(10 * time.Minute),
		},
		Policy: Policy{
			PauseOnCaptcha: true,
			Dialog: DialogPolicy{Alert: "accept", Confirm: "ask", Prompt: "ask", BeforeUnload: "accept",
				AskTimeout: Duration(2 * time.Minute)},
		},
		HITL:      HITL{AgentReadsWhilePaused: true, LoginPrivate: true, MaxPause: Duration(2 * time.Hour)},
		Browser:   Browser{Headless: "auto", Source: "auto"},
		Display:   Display{Mode: "auto", Size: "auto", Depth: 24, Share: true},
		Uploads:   Uploads{AllowedRoots: []string{}},
		Downloads: Downloads{Dir: filepath.Join(d.Data, "downloads")},
		Network: Network{BodyPolicy: "auto", MaxEntries: 5000, BodyMaxMB: 10, BodyMemoryMB: 64,
			RedactHeaders: []string{}, RedactKeys: []string{}},
		Secrets:   Secrets{Source: "vault", ScriptedSites: "auto", EvalGuard: "site", GuessLimit: 3},
		MCP:       MCP{Tools: "all", MaxTokens: 3000, Backend: "own"},
		Update:    Update{Check: true, Channel: "stable"},
		Webhooks:  Webhooks{URLs: []string{}, Events: []string{}, Timeout: Duration(10 * time.Second), MaxAttempts: 8, QueueSize: 1000},
		Stealth:   Stealth{Identity: true},
		Input:     Input{Mode: "fast"},
		Proxy:     Proxy{Check: "on", CheckURL: DefaultProxyCheckURL},
		Pace:      Pace{Mode: "standard"},
		Walls:     Walls{OnDetect: "notice"},
		Geo:       Geo{Mode: "auto"},
		Shots:     Shots{MaxDim: 1568, MaxBytes: 5 << 20},
		Dashboard: Dashboard{Enabled: true},
		Live:      Live{FPS: 10, Quality: 60, MaxWidth: 1280, MaxHeight: 800, MaxViewers: 5, PrivateTakeover: true},
		Record: Record{Enabled: true, Thumbs: "off", Locators: true, RetentionDays: 7, MaxSessionMB: 256, ExportMaxMB: 1024,
			KeepNetwork: "meta", ReplayTimeoutMS: 10000, ReplayMaxSteps: 200, DOMRateKB: 256, DOMMaxMB: 256},
		Pool:    defaultPool(),
		Cluster: defaultCluster(),
	}
}

// Validate checks value ranges and enumerations. Errors name the key.
func (c *Config) Validate() error {
	var errs []error
	bad := func(key, format string, args ...any) {
		errs = append(errs, &ValueError{Key: key, Problem: fmt.Sprintf(format, args...)})
	}
	oneOf := func(key, v string, allowed ...string) {
		for _, a := range allowed {
			if v == a {
				return
			}
		}
		bad(key, "%q is not one of %s", v, strings.Join(allowed, ", "))
	}
	if c.Server.Port < 0 || c.Server.Port > 65535 {
		bad("server.port", "%d is not a TCP port (0-65535)", c.Server.Port)
	}
	if err := checkBind(c.Server.Bind); err != nil {
		bad("server.bind", "%v", err)
	} else {
		// "[::1]" and "::1" are one address; listeners take it without brackets.
		if ip := net.ParseIP(strings.Trim(c.Server.Bind, "[]")); ip != nil {
			c.Server.Bind = ip.String()
		}
		if p := c.Server.remoteProblem(); p != "" {
			bad("server.bind", "%s", p)
		}
	}
	if p := c.Server.Socket; p != "" {
		if !filepath.IsAbs(p) {
			bad("server.socket", "%q must be an absolute path", clipValue(p, 120))
		} else if len(p) > maxSocketPath {
			bad("server.socket", "%q is longer than the %d bytes a Unix socket path may have", clipValue(p, 120), maxSocketPath)
		}
	}
	for _, f := range []struct{ key, v string }{
		{"server.api_token_file", c.Server.APITokenFile}, {"server.operator_token_file", c.Server.OperatorTokenFile}} {
		if f.v != "" && !filepath.IsAbs(f.v) {
			bad(f.key, "%q must be an absolute path", clipValue(f.v, 120))
		}
	}
	if c.Server.APIToken != "" && c.Server.APITokenFile != "" {
		bad("server.api_token_file", "set either server.api_token or server.api_token_file, not both")
	}
	if c.Server.OperatorToken != "" && c.Server.OperatorTokenFile != "" {
		bad("server.operator_token_file", "set either server.operator_token or server.operator_token_file, not both")
	}
	if a, o := c.Server.APITokenFile, c.Server.OperatorTokenFile; a != "" && o != "" && sameFile(a, o) {
		bad("server.operator_token_file", "must not be the agent token's file")
	}
	for _, o := range c.Server.AllowedOrigins {
		if err := checkOrigin(o); err != nil {
			bad("server.allowed_origins", "%v", err)
		}
	}
	c.Server.validateRemote(bad)
	if c.Sessions.Max < 1 {
		bad("sessions.max", "%d must be at least 1", c.Sessions.Max)
	}
	c.Pool.check(c.Sessions.Max, bad)
	c.Cluster.check(bad)
	if c.Sessions.Engine == "cloak" {
		bad("sessions.engine", "%q is not available in this build; use chrome", c.Sessions.Engine)
	} else {
		oneOf("sessions.engine", c.Sessions.Engine, "chrome")
	}
	c.Browser.Headless = strings.ToLower(strings.TrimSpace(c.Browser.Headless))
	oneOf("browser.headless", c.Browser.Headless, "auto", "true", "false")
	oneOf("policy.dialog.alert", c.Policy.Dialog.Alert, "accept", "dismiss", "ask")
	oneOf("policy.dialog.confirm", c.Policy.Dialog.Confirm, "accept", "dismiss", "ask")
	oneOf("policy.dialog.prompt", c.Policy.Dialog.Prompt, "accept", "dismiss", "ask")
	oneOf("policy.dialog.beforeunload", c.Policy.Dialog.BeforeUnload, "accept", "dismiss", "ask")
	if t := c.Policy.Dialog.AskTimeout.Std(); t > 0 && (t < time.Second || t > time.Hour) {
		bad("policy.dialog.ask_timeout", "%s must be between 1s and 1h (0 means the default)", c.Policy.Dialog.AskTimeout)
	}
	if t := c.Sessions.LeaseTTL.Std(); t > 2*time.Hour {
		bad("sessions.lease_ttl", "%s is longer than the 2h maximum", c.Sessions.LeaseTTL)
	}
	oneOf("network.body_policy", c.Network.BodyPolicy, "auto", "all", "none")
	if c.Network.MaxEntries < 100 || c.Network.MaxEntries > MaxNetworkEntries {
		bad("network.max_entries", "%d must be between 100 and %d", c.Network.MaxEntries, MaxNetworkEntries)
	}
	if c.Network.BodyMaxMB < 1 || c.Network.BodyMaxMB > 1024 {
		bad("network.body_max_mb", "%d must be between 1 and 1024", c.Network.BodyMaxMB)
	}
	if c.Network.BodyMemoryMB < 1 || c.Network.BodyMemoryMB > 8192 {
		bad("network.body_memory_mb", "%d must be between 1 and 8192", c.Network.BodyMemoryMB)
	} else if c.Network.BodyMaxMB > c.Network.BodyMemoryMB {
		bad("network.body_max_mb", "%d is more than network.body_memory_mb (%d): a body that large could never be kept",
			c.Network.BodyMaxMB, c.Network.BodyMemoryMB)
	}
	for _, h := range c.Network.RedactHeaders {
		if strings.TrimSpace(h) == "" || strings.ContainsAny(h, " :\r\n") {
			bad("network.redact_headers", "%q is not a header name", h)
		}
	}
	for _, k := range c.Network.RedactKeys {
		if strings.TrimSpace(k) == "" {
			bad("network.redact_keys", "names must not be empty")
		}
	}
	oneOf("secrets.source", c.Secrets.Source, "vault", "host", "vault+host", "off")
	c.Secrets.ScriptedSites = strings.ToLower(strings.TrimSpace(c.Secrets.ScriptedSites))
	oneOf("secrets.scripted_sites", c.Secrets.ScriptedSites, "auto", "refuse", "off")
	c.Secrets.EvalGuard = strings.ToLower(strings.TrimSpace(c.Secrets.EvalGuard))
	oneOf("secrets.eval_guard", c.Secrets.EvalGuard, "site", "document")
	if c.Secrets.GuessLimit < 0 || c.Secrets.GuessLimit > 1000 {
		bad("secrets.guess_limit", "%d must be between 0 and 1000", c.Secrets.GuessLimit)
	}
	if c.MCP.MaxTokens < 1 || c.MCP.MaxTokens > MaxObservationTokens {
		bad("mcp.max_tokens", "%d must be between 1 and %d", c.MCP.MaxTokens, MaxObservationTokens)
	}
	if p := c.MCP.ToolPrefix; len(p) > MaxToolPrefix || strings.TrimLeft(p, toolNameChars) != "" {
		bad("mcp.tool_prefix", "%q must be at most %d letters, digits, '_' or '-'", clipValue(p, 80), MaxToolPrefix)
	}
	if strings.TrimSpace(c.MCP.Tools) == "" {
		bad("mcp.tools", `must be "all" or a comma-separated list of tool names`)
	}
	oneOf("update.channel", c.Update.Channel, "stable", "beta")
	oneOf("mcp.backend", c.MCP.Backend, "own", "service")
	if len(c.Webhooks.Events) > 0 {
		if _, err := webhook.ExpandEvents(c.Webhooks.Events); err != nil {
			bad("webhooks.events", "%v", err)
		}
	}
	if t := c.Webhooks.Timeout.Std(); t < time.Second || t > time.Minute {
		bad("webhooks.timeout", "%s must be between 1s and 60s", c.Webhooks.Timeout)
	}
	if n := c.Webhooks.MaxAttempts; n < 1 || n > 20 {
		bad("webhooks.max_attempts", "%d must be between 1 and 20", n)
	}
	if n := c.Webhooks.QueueSize; n < 1 || n > 100_000 {
		bad("webhooks.queue_size", "%d must be between 1 and 100000", n)
	}
	if strings.TrimSpace(c.Downloads.Dir) == "" {
		bad("downloads.dir", "must not be empty")
	}
	c.Input.Mode = strings.ToLower(strings.TrimSpace(c.Input.Mode))
	oneOf("input.mode", c.Input.Mode, "fast", "careful", "off")
	if v := c.Input.Speed; v != 0 && !(v >= 0.5 && v <= 2) {
		bad("input.speed", "%v must be between 0.5 and 2 (0 means the persona's speed)", v)
	}
	if c.Proxy.Default != "" {
		if _, err := proxy.ParseSpec(c.Proxy.Default); err != nil {
			bad("proxy.default", "%v", err)
		}
	}
	if n := c.Proxy.DefaultSecret; n != "" {
		if c.Proxy.Default == "" {
			bad("proxy.default_secret", "is set without proxy.default")
		} else if spec, err := proxy.ParseSpec(c.Proxy.Default); err == nil && spec.HasCredentials() {
			bad("proxy.default_secret", "proxy.default already names its credentials with placeholders; set one or the other")
		}
		if !secretName.MatchString(n) {
			bad("proxy.default_secret", "%q is not a secret name such as PROXY_LOGIN", clipValue(n, 80))
		}
	}
	c.Browser.Source = strings.ToLower(strings.TrimSpace(c.Browser.Source))
	oneOf("browser.source", c.Browser.Source, "auto", "system", "cft")
	c.Pace.Mode = strings.ToLower(strings.TrimSpace(c.Pace.Mode))
	oneOf("pace.mode", c.Pace.Mode, "off", "standard", "strict")
	c.Walls.OnDetect = strings.ToLower(strings.TrimSpace(c.Walls.OnDetect))
	oneOf("walls.on_detect", c.Walls.OnDetect, "notice", "pause")
	if t := c.HITL.MaxPause.Std(); t != 0 && (t < time.Minute || t > 7*24*time.Hour) {
		bad("hitl.max_pause", "%s must be between 1m and 168h (0 means no bound)", c.HITL.MaxPause)
	}
	c.Geo.Mode = strings.ToLower(strings.TrimSpace(c.Geo.Mode))
	oneOf("geo.mode", c.Geo.Mode, "auto", "offline", "off")
	if u := strings.TrimSpace(c.Geo.URL); u != "" {
		if !filepath.IsAbs(u) {
			pu, err := url.Parse(u)
			switch {
			case err != nil:
				bad("geo.url", "%q is not a URL", clipValue(maskURL(u), 120))
			case pu.Scheme == "file":
			case (pu.Scheme == "http" || pu.Scheme == "https") && pu.Host != "" && pu.User == nil:
			default:
				bad("geo.url", "%q must be an http(s) URL without credentials, a file:// URL or an absolute path", clipValue(maskURL(u), 120))
			}
		}
	}
	for _, r := range []struct {
		key          string
		v, low, high int
	}{
		{"live.fps", c.Live.FPS, 1, 30},
		{"live.quality", c.Live.Quality, 10, 95},
		{"live.max_width", c.Live.MaxWidth, 320, 3840},
		{"live.max_height", c.Live.MaxHeight, 240, 2160},
		{"live.max_viewers", c.Live.MaxViewers, 1, 20},
	} {
		if r.v < r.low || r.v > r.high {
			bad(r.key, "%d must be between %d and %d", r.v, r.low, r.high)
		}
	}
	if v := c.Shots.MaxDim; v < 256 || v > 16384 {
		bad("screenshot.max_dim", "%d must be between 256 and 16384", v)
	}
	if v := c.Shots.MaxBytes; v < 64<<10 || v > 32<<20 {
		bad("screenshot.max_bytes", "%d must be between %d (64 KiB) and %d (32 MiB)", v, 64<<10, 32<<20)
	}
	oneOf("proxy.check", c.Proxy.Check, "on", "warn", "off")
	if u := c.Proxy.CheckURL; u != "" || c.Proxy.Check != "off" {
		if pu, err := url.Parse(u); err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" || pu.User != nil {
			bad("proxy.check_url", "%q must be an http or https URL without credentials", clipValue(maskURL(u), 120))
		}
	}
	c.Display.Mode = strings.ToLower(strings.TrimSpace(c.Display.Mode))
	oneOf("display.mode", c.Display.Mode, "auto", "native", "virtual", "off")
	c.Display.Size = strings.ToLower(strings.TrimSpace(c.Display.Size))
	if c.Display.Size != "auto" {
		if w, h, ok := c.Display.FixedSize(); !ok {
			bad("display.size", "%q is not auto or a size such as 1920x1080", clipValue(c.Display.Size, 40))
		} else if w < 640 || h < 480 || w > 8192 || h > 8192 {
			bad("display.size", "%dx%d is outside 640x480 to 8192x8192", w, h)
		}
	}
	if d := c.Display.Depth; d != 24 && d != 30 {
		bad("display.depth", "%d must be 24 or 30", d)
	}
	c.Record.Thumbs = strings.ToLower(strings.TrimSpace(c.Record.Thumbs))
	oneOf("record.thumbs", c.Record.Thumbs, "off", "after", "both")
	c.Record.Visual = strings.ToLower(strings.TrimSpace(c.Record.Visual))
	if c.Record.Visual != "" {
		oneOf("record.visual", c.Record.Visual, "off", "screenshots", "dom", "both")
	}
	// An unset visual stays unset: it follows thumbs (VisualMode), also when a program sets thumbs
	// after validation.
	switch v := c.Record.Visual; {
	case v == "":
	case (v == "off" || v == "dom") && c.Record.Thumbs != "off":
		bad("record.visual", "%s turns screenshots off, but record.thumbs is %s; set record.visual to screenshots or both", v, c.Record.Thumbs)
	default:
		c.Record.Thumbs = c.Record.ThumbsMode()
	}
	if v := c.Record.DOMRateKB; v < 16 || v > 65536 {
		bad("record.dom_rate_kb", "%d must be between 16 and 65536", v)
	}
	if v := c.Record.DOMMaxMB; v < 1 || v > 65536 {
		bad("record.dom_max_mb", "%d must be between 1 and 65536", v)
	}
	c.Record.KeepNetwork = strings.ToLower(strings.TrimSpace(c.Record.KeepNetwork))
	oneOf("record.keep_network", c.Record.KeepNetwork, "off", "meta", "bodies")
	if v := c.Record.RetentionDays; v < 0 || v > 3650 {
		bad("record.retention_days", "%d must be between 0 (keep) and 3650", v)
	}
	if v := c.Record.MaxSessionMB; v < 1 || v > 65536 {
		bad("record.max_session_mb", "%d must be between 1 and 65536", v)
	}
	if v := c.Record.ExportMaxMB; v < 1 || v > 65536 {
		bad("record.export_max_mb", "%d must be between 1 and 65536", v)
	}
	if v := c.Record.ReplayTimeoutMS; v < 500 || v > 120000 {
		bad("record.replay_timeout_ms", "%d must be between 500 and 120000", v)
	}
	if v := c.Record.ReplayMaxSteps; v < 1 || v > 1000 {
		bad("record.replay_max_steps", "%d must be between 1 and 1000", v)
	}
	return errors.Join(errs...)
}

// ValueError reports an invalid value for a key.
type ValueError struct {
	Key     string
	Problem string
	// Origin says where the value came from; it is filled in by Load.
	Origin Origin
}

func (e *ValueError) Error() string {
	if e.Origin.Source == SourceDefault && e.Origin.Name == "" {
		return fmt.Sprintf("%s: %s", e.Key, e.Problem)
	}
	return fmt.Sprintf("%s: %s (set by %s)", e.Key, e.Problem, e.Origin)
}

// Duration is a time.Duration written as a string such as "30m" or "1h30m"; "0" means none.
type Duration time.Duration

// Std returns d as a time.Duration.
func (d Duration) Std() time.Duration { return time.Duration(d) }

// String formats d compactly: "30m", "1h30m", "0".
func (d Duration) String() string {
	if d == 0 {
		return "0"
	}
	s := time.Duration(d).String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// MarshalText implements encoding.TextMarshaler.
func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler. Negative durations are rejected.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(strings.TrimSpace(string(b)))
	if err != nil {
		return fmt.Errorf("%q is not a duration (use e.g. 30s, 10m, 1h30m or 0)", string(b))
	}
	if v < 0 {
		return fmt.Errorf("%q must not be negative", string(b))
	}
	*d = Duration(v)
	return nil
}

// Secret is a string that never prints: String, GoString, MarshalJSON and MarshalText all return
// "********" (or "" when empty), so logging or encoding a Config cannot leak it. Read the real
// value with Reveal.
type Secret string

const masked = "********"

// Reveal returns the real value.
func (s Secret) Reveal() string { return string(s) }

func (s Secret) mask() string {
	if s == "" {
		return ""
	}
	return masked
}

// String implements fmt.Stringer with the masked value.
func (s Secret) String() string { return s.mask() }

// GoString implements fmt.GoStringer with the masked value.
func (s Secret) GoString() string { return strconv.Quote(s.mask()) }

// MarshalJSON encodes the masked value.
func (s Secret) MarshalJSON() ([]byte, error) { return json.Marshal(s.mask()) }

// MarshalText encodes the masked value.
func (s Secret) MarshalText() ([]byte, error) { return []byte(s.mask()), nil }

// UnmarshalText stores the real value (config file, environment, flags).
func (s *Secret) UnmarshalText(b []byte) error {
	*s = Secret(b)
	return nil
}

// secretName is the form of a secret name (the vault normalizes case).
var secretName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

var hostnamePattern = regexp.MustCompile(`^(?i)[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

// checkBind accepts an IP address or a hostname, without port or scheme.
func checkBind(bind string) error {
	b := strings.TrimSpace(bind)
	switch {
	case b == "":
		return errors.New("must not be empty")
	case b != bind:
		return fmt.Errorf("%q has surrounding spaces", bind)
	case strings.Contains(b, "://"):
		return fmt.Errorf("%q must be an address, not a URL", bind)
	}
	if net.ParseIP(strings.Trim(b, "[]")) != nil {
		return nil
	}
	if strings.Contains(b, ":") {
		return fmt.Errorf("%q must not include a port; set server.port instead", bind)
	}
	if len(b) > 253 || !hostnamePattern.MatchString(b) {
		return fmt.Errorf("%q is not an IP address or hostname", bind)
	}
	return nil
}

// sameFile reports whether two paths name one file: the same cleaned path, the same path once
// symbolic links are resolved, or the same file on disk.
func sameFile(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if a == b {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	if errA == nil && errB == nil && ra == rb {
		return true
	}
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(fa, fb)
}

// checkOrigin accepts a browser origin: http or https, a host, an optional port, nothing else.
func checkOrigin(o string) error {
	scheme, rest, ok := strings.Cut(o, "://")
	if !ok || (scheme != "http" && scheme != "https") {
		return fmt.Errorf("%q must start with http:// or https://", clipValue(o, 120))
	}
	if rest == "" || strings.ContainsAny(rest, "/?#@ \t") {
		return fmt.Errorf("%q must be scheme://host[:port], without a path", clipValue(o, 120))
	}
	host := rest
	if h, p, err := net.SplitHostPort(rest); err == nil {
		n, perr := strconv.Atoi(p)
		if perr != nil || n < 1 || n > 65535 {
			return fmt.Errorf("%q has an invalid port", clipValue(o, 120))
		}
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "*" || (net.ParseIP(host) == nil && !hostnamePattern.MatchString(host)) {
		return fmt.Errorf("%q is not a single origin", clipValue(o, 120))
	}
	return nil
}

// IsLoopback reports whether a bind address only listens on this machine.
func IsLoopback(bind string) bool { return isLoopback(bind) }

// isLoopback reports whether bind only listens on this machine.
func isLoopback(bind string) bool {
	if strings.EqualFold(bind, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(bind, "[]"))
	return ip != nil && ip.IsLoopback()
}

// MaxKeyRate bounds server.key_rate.
const MaxKeyRate = 100000

// validateRemote checks the settings for reaching the service from other machines.
func (s *Server) validateRemote(bad func(key, format string, args ...any)) {
	for _, f := range []struct{ key, v string }{{"server.tls_cert", s.TLSCert}, {"server.tls_key", s.TLSKey}} {
		if f.v != "" && !filepath.IsAbs(f.v) {
			bad(f.key, "%q must be an absolute path", clipValue(f.v, 120))
		}
	}
	if (s.TLSCert == "") != (s.TLSKey == "") {
		bad("server.tls_key", "set both server.tls_cert and server.tls_key, or neither")
	}
	for _, p := range s.TrustedProxies {
		if _, err := ParseNet(p); err != nil {
			bad("server.trusted_proxies", "%v", err)
		}
	}
	if s.KeyRate < 1 || s.KeyRate > MaxKeyRate {
		bad("server.key_rate", "%d must be between 1 and %d requests per minute", s.KeyRate, MaxKeyRate)
	}
}

// TLS reports whether the TCP listener speaks HTTPS.
func (s Server) TLS() bool { return s.TLSCert != "" && s.TLSKey != "" }

// TransportProblem says why a non-loopback listener would carry plain HTTP without
// server.insecure_remote, or "".
func (s Server) TransportProblem() string {
	if isLoopback(s.Bind) || s.TLS() || s.InsecureRemote {
		return ""
	}
	return fmt.Sprintf("%q is reachable from other machines over plain HTTP; set server.tls_cert and server.tls_key, or server.insecure_remote = true on a network you trust", s.Bind)
}

// ParseNet parses an address ("10.0.0.5", "::1") or a network ("10.0.0.0/8") into a network.
func ParseNet(v string) (netip.Prefix, error) {
	v = strings.TrimSpace(v)
	if strings.Contains(v, "/") {
		p, err := netip.ParsePrefix(v)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("%q is not an address or a network (CIDR)", clipValue(v, 60))
		}
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(v)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%q is not an address or a network (CIDR)", clipValue(v, 60))
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}
