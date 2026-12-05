// Package webhook delivers selected events of the event bus to HTTP endpoints the operator
// configured, signed with a key per endpoint.
//
// Endpoints come from the configuration only (webhooks.urls); no agent tool, agent route or
// agent command can add, change or list them. A delivery carries the event envelope exactly as
// the bus stored it, after secret masking, and masked once more just before it is sent. Events
// captured while a person had a session under a private pause are never delivered.
//
// Delivery never blocks the bus or an agent's call: events go into a bounded queue per endpoint,
// a full queue drops the event and counts it, and each endpoint has one worker that sends in
// order, retries with exponential backoff and gives up after a set number of attempts.
package webhook

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// AllowedEvents are the event types an endpoint may receive: low-volume events about the life of
// sessions and the moments a person may need to act. High-volume types (network, console,
// tabs, leases) are not offered.
var AllowedEvents = []string{
	"auth.failed",
	"auth.locked",
	"browser.crashed",
	"browser.restarted",
	"browser.unresponsive",
	"display.failed",
	"download.done",
	"download.failed",
	"key.created",
	"key.expired",
	"key.revoked",
	"key.rotated",
	"node.down",
	"node.draining",
	"node.restarted",
	"node.up",
	"profile.force_closed",
	"secret.provided",
	"secret.requested",
	"session.closed",
	"session.crashed",
	"session.created",
	"session.pause_expired",
	"session.paused",
	"session.ready",
	"session.resumed",
	"stealth.wall",
	"tab.crashed",
}

// DefaultEvents is webhooks.events when the configuration sets none.
var DefaultEvents = []string{
	"session.ready", "session.closed", "session.crashed",
	"session.paused", "session.resumed", "session.pause_expired",
	"stealth.wall", "download.done", "secret.requested",
	"display.failed", "browser.crashed",
}

// TestEventType is the type of the event a test delivery sends.
const TestEventType = "webhook.test"

// ExpandEvents turns a list of event types and globs ('*' matches any run of characters) into
// the sorted set of allowed types they select. A pattern that selects no allowed type is an
// error, so a typo or a high-volume type is refused instead of silently ignored.
func ExpandEvents(patterns []string) ([]string, error) {
	set := map[string]bool{}
	var bad []string
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		n := 0
		for _, t := range AllowedEvents {
			if globMatch(p, t) {
				set[t] = true
				n++
			}
		}
		if n == 0 {
			bad = append(bad, fmt.Sprintf("%q", clip(p, 60)))
		}
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%s selects no deliverable event (allowed: %s)", strings.Join(bad, ", "),
			strings.Join(AllowedEvents, ", "))
	}
	out := make([]string, 0, len(set))
	for t := range set {
		out = append(out, t)
	}
	sort.Strings(out)
	return out, nil
}

// globMatch reports whether s matches p, where '*' matches any run of characters.
func globMatch(p, s string) bool {
	if p == "" {
		return false
	}
	parts := strings.Split(p, "*")
	if len(parts) == 1 {
		return p == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(s, mid)
		if i < 0 {
			return false
		}
		s = s[i+len(mid):]
	}
	return strings.HasSuffix(s, last)
}

// ValidateURL checks an endpoint URL: http or https with a host, no fragment; plain http only to
// a loopback address unless allowHTTP. The error never repeats the URL beyond its scheme and
// host, since paths and queries often carry tokens.
func ValidateURL(raw string, allowHTTP bool) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || u.Opaque != "" {
		return errors.New("is not an absolute http(s) URL with a host name")
	}
	if u.User != nil {
		// Credentials in a URL would sit in the configuration and could reach logs; receivers
		// authenticate deliveries by their signature.
		return fmt.Errorf("%s must not carry user info (name:password@); deliveries are signed instead", MaskURL(raw))
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !allowHTTP && !loopbackHost(u.Hostname()) {
			return fmt.Errorf("%s uses plain http to a host that is not loopback; use https, or set webhooks.allow_http = true", MaskURL(raw))
		}
	default:
		return fmt.Errorf("%s must use http or https", MaskURL(raw))
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("%s must not have a #fragment", MaskURL(raw))
	}
	if u.Port() != "" {
		if n, err := strconv.Atoi(u.Port()); err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("%s has an invalid port", MaskURL(raw))
		}
	}
	return nil
}

func loopbackHost(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// MaskURL shows only the scheme and host of a URL: its user info, path and query may hold
// tokens. Anything unparsable is hidden whole.
func MaskURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "[url]"
	}
	out := u.Scheme + "://" + u.Host
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		out += "/…"
	}
	return out
}

// EndpointID names an endpoint by its URL: stable across restarts and reorderings of the list,
// and revealing nothing of the URL.
func EndpointID(raw string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(raw)))
	return "wh_" + hex.EncodeToString(sum[:5])
}

// EndpointSpec is one configured endpoint before it is resolved.
type EndpointSpec struct {
	URL    string
	Events []string // allowed types (see ExpandEvents)
}

// Specs validates the configured URLs and event patterns and returns one spec per distinct URL.
// Errors name the list position, never the URL itself.
func Specs(urls, events []string, allowHTTP bool) ([]EndpointSpec, error) {
	if len(events) == 0 {
		events = DefaultEvents
	}
	types, err := ExpandEvents(events)
	if err != nil {
		return nil, fmt.Errorf("webhooks.events: %w", err)
	}
	var out []EndpointSpec
	var errs []error
	seen := map[string]bool{}
	for i, u := range urls {
		u = strings.TrimSpace(u)
		if err := ValidateURL(u, allowHTTP); err != nil {
			errs = append(errs, fmt.Errorf("webhooks.urls[%d]: %w", i, err))
			continue
		}
		if seen[u] {
			continue
		}
		seen[u] = true
		out = append(out, EndpointSpec{URL: u, Events: slices.Clone(types)})
	}
	return out, errors.Join(errs...)
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
