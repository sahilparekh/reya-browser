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
	Policy    Policy    `toml:"policy"`
	HITL      HITL      `toml:"hitl"`
	Uploads   Uploads   `toml:"uploads"`
	Downloads Downloads `toml:"downloads"`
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
	// DefaultHeadless starts new sessions without a window.
	DefaultHeadless bool `toml:"default_headless"`
	// IdleTimeout closes a session after this long without calls; 0 never closes it.
	IdleTimeout Duration `toml:"idle_timeout"`
	// Engine is the default browser engine: chrome or cloak.
	Engine string `toml:"engine"`
}

// Policy configures automatic behavior on pages.
type Policy struct {
	// PauseOnCaptcha pauses the session for a human when a CAPTCHA is detected.
	PauseOnCaptcha bool `toml:"pause_on_captcha"`
	// Dialog is how JavaScript dialogs are answered automatically.
	Dialog DialogPolicy `toml:"dialog"`
}

// DialogPolicy is the automatic answer, accept or dismiss, per JavaScript dialog type.
type DialogPolicy struct {
	Alert        string `toml:"alert"`
	Confirm      string `toml:"confirm"`
	Prompt       string `toml:"prompt"`
	BeforeUnload string `toml:"beforeunload"`
}

// HITL configures human-in-the-loop behavior.
type HITL struct {
	// AgentReadsWhilePaused lets read-only tools run while a human is in control.
	AgentReadsWhilePaused bool `toml:"agent_reads_while_paused"`
}

// Uploads limits which files pages may receive.
type Uploads struct {
	// AllowedRoots are directories (a leading ~ means the home directory) files may be uploaded from.
	AllowedRoots []string `toml:"allowed_roots"`
}

// Downloads configures where downloads are saved.
type Downloads struct {
	// Dir is the downloads root; each session gets a subdirectory.
	Dir string `toml:"dir"`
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

// MaxObservationTokens is the hard cap for mcp.max_tokens.
const MaxObservationTokens = 20000

// Default returns the built-in defaults. Paths that depend on the data directory use d.
func Default(d Dirs) Config {
	return Config{
		Server: Server{Port: 9333, Bind: "127.0.0.1", AllowedHosts: []string{}},
		Sessions: Sessions{
			Max:         8,
			IdleTimeout: Duration(30 * time.Minute),
			Engine:      "chrome",
		},
		Policy: Policy{
			PauseOnCaptcha: true,
			Dialog:         DialogPolicy{Alert: "accept", Confirm: "dismiss", Prompt: "dismiss", BeforeUnload: "accept"},
		},
		HITL:      HITL{AgentReadsWhilePaused: true},
		Uploads:   Uploads{AllowedRoots: []string{"~/Downloads", "~/Documents"}},
		Downloads: Downloads{Dir: filepath.Join(d.Data, "downloads")},
		MCP:       MCP{Tools: "all", MaxTokens: 3000},
		Update:    Update{Check: true, Channel: "stable"},
		Webhooks:  Webhooks{URLs: []string{}},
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
	oneOf("policy.dialog.alert", c.Policy.Dialog.Alert, "accept", "dismiss")
	oneOf("policy.dialog.confirm", c.Policy.Dialog.Confirm, "accept", "dismiss")
	oneOf("policy.dialog.prompt", c.Policy.Dialog.Prompt, "accept", "dismiss")
	oneOf("policy.dialog.beforeunload", c.Policy.Dialog.BeforeUnload, "accept", "dismiss")
	if c.MCP.MaxTokens < 1 || c.MCP.MaxTokens > MaxObservationTokens {
		bad("mcp.max_tokens", "%d must be between 1 and %d", c.MCP.MaxTokens, MaxObservationTokens)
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
