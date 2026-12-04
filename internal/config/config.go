package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Config is the effective configuration. Every leaf field has a dotted key (its TOML path, e.g.
// "sessions.max") and an environment variable REYA_BROWSER_<KEY> with dots turned into
// underscores (e.g. REYA_BROWSER_SESSIONS_MAX).
type Config struct {
	Server    Server    `toml:"server"`
	Sessions  Sessions  `toml:"sessions"`
	Browser   Browser   `toml:"browser"`
	Policy    Policy    `toml:"policy"`
	HITL      HITL      `toml:"hitl"`
	Uploads   Uploads   `toml:"uploads"`
	Downloads Downloads `toml:"downloads"`
	Network   Network   `toml:"network"`
	Secrets   Secrets   `toml:"secrets"`
	MCP       MCP       `toml:"mcp"`
	Update    Update    `toml:"update"`
	Webhooks  Webhooks  `toml:"webhooks"`
}

// Server configures the local API listener.
type Server struct {
	// Port is the TCP port on Bind; 0 picks a free port.
	Port int `toml:"port"`
	// Bind is the TCP listen address. Anything but loopback requires an API token.
	Bind string `toml:"bind"`
	// AllowedHosts are extra Host header values accepted besides loopback names.
	AllowedHosts []string `toml:"allowed_hosts"`
	// IdleExit stops the service after this long without sessions or clients; 0 never stops.
	IdleExit Duration `toml:"idle_exit"`
	// APIToken overrides the generated API token. It is never printed.
	APIToken Secret `toml:"api_token" env:"REYA_BROWSER_API_TOKEN"`
}

// Sessions configures browser sessions.
type Sessions struct {
	// Max is the number of sessions that may run at once.
	Max int `toml:"max"`
	// IdleTimeout closes a session after this long without calls; 0 never closes it.
	IdleTimeout Duration `toml:"idle_timeout"`
	// Engine is the default browser engine: chrome or cloak.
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
	// PauseOnCaptcha pauses the session for a human when a CAPTCHA is detected.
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

// Uploads limits which files pages may receive.
type Uploads struct {
	// AllowedRoots are directories (a leading ~ means the home directory) files may be uploaded
	// from, besides each session's own upload and download folders.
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
}

// MCP configures the MCP server.
type MCP struct {
	// Tools is "all" or a comma-separated list of tool names to expose.
	Tools string `toml:"tools"`
	// ToolPrefix is prepended to tool names for clients that don't namespace tools.
	ToolPrefix string `toml:"tool_prefix"`
	// Structured adds structured content and output schemas to results.
	Structured bool `toml:"structured"`
	// MaxTokens is the default cap on returned observation text.
	MaxTokens int `toml:"max_tokens"`
}

// Update configures update checks.
type Update struct {
	// Check enables the daily check for a newer release (it only notifies).
	Check bool `toml:"check"`
	// Channel is stable or beta.
	Channel string `toml:"channel"`
}

// Webhooks configures event delivery to HTTP endpoints.
type Webhooks struct {
	// URLs receive event notifications. They often embed tokens, so `config show` masks their
	// userinfo and query strings.
	URLs []string `toml:"urls" redact:"url"`
}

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
		Server: Server{Port: 9333, Bind: "127.0.0.1", AllowedHosts: []string{}},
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
		HITL:      HITL{AgentReadsWhilePaused: true},
		Browser:   Browser{Headless: "auto"},
		Uploads:   Uploads{AllowedRoots: []string{}},
		Downloads: Downloads{Dir: filepath.Join(d.Data, "downloads")},
		Network: Network{BodyPolicy: "auto", MaxEntries: 5000, BodyMaxMB: 10, BodyMemoryMB: 64,
			RedactHeaders: []string{}, RedactKeys: []string{}},
		Secrets:  Secrets{Source: "vault"},
		MCP:      MCP{Tools: "all", MaxTokens: 3000},
		Update:   Update{Check: true, Channel: "stable"},
		Webhooks: Webhooks{URLs: []string{}},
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
	} else if !isLoopback(c.Server.Bind) && c.Server.APIToken.Reveal() == "" {
		bad("server.bind", "%q is reachable from other machines; set server.api_token (or REYA_BROWSER_API_TOKEN) first", c.Server.Bind)
	}
	if c.Sessions.Max < 1 {
		bad("sessions.max", "%d must be at least 1", c.Sessions.Max)
	}
	oneOf("sessions.engine", c.Sessions.Engine, "chrome", "cloak")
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
	if strings.TrimSpace(c.Downloads.Dir) == "" {
		bad("downloads.dir", "must not be empty")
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

// isLoopback reports whether bind only listens on this machine.
func isLoopback(bind string) bool {
	if strings.EqualFold(bind, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(bind, "[]"))
	return ip != nil && ip.IsLoopback()
}
