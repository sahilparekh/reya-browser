package console

import (
	"net/url"
	"regexp"
	"strings"
)

// defaultRedactor is used when Config.Redactor is nil. It hides userinfo and
// the values of query and fragment parameters whose names look like
// credentials. The network package's rule-based Redactor is stricter about
// names and should be passed when available, so both use the same rules.
type defaultRedactor struct{}

const redacted = "[redacted]"

// credentialKey matches parameter names that carry credentials.
var credentialKey = regexp.MustCompile(`(?i)(pass|pwd|secret|token|auth|key|sig|session|otp|code|credential|jwt|bearer|assertion)`)

var urlInText = regexp.MustCompile("[A-Za-z][A-Za-z0-9+.\\-]*://[^\\s\"'<>`]+")

func (defaultRedactor) URL(u string) (string, int) { return redactURL(u) }

func (defaultRedactor) Text(s string) (string, int) {
	if !strings.Contains(s, "://") {
		return s, 0
	}
	n := 0
	out := urlInText.ReplaceAllStringFunc(s, func(u string) string {
		v, k := redactURL(u)
		n += k
		return v
	})
	return out, n
}

func redactURL(u string) (string, int) {
	n := 0
	if i := strings.Index(u, "://"); i >= 0 {
		rest := u[i+3:]
		end := strings.IndexAny(rest, "/?#")
		if end < 0 {
			end = len(rest)
		}
		if at := strings.LastIndexByte(rest[:end], '@'); at >= 0 {
			u = u[:i+3] + redacted + "@" + rest[at+1:]
			n++
		}
	}
	base, frag, hasFrag := strings.Cut(u, "#")
	if path, q, ok := strings.Cut(base, "?"); ok {
		v, k := redactPairs(q)
		n += k
		base = path + "?" + v
	}
	if !hasFrag {
		return base, n
	}
	if route, q, ok := strings.Cut(frag, "?"); ok {
		v, k := redactPairs(q)
		return base + "#" + route + "?" + v, n + k
	}
	v, k := redactPairs(frag)
	return base + "#" + v, n + k
}

func redactPairs(s string) (string, int) {
	if s == "" {
		return s, 0
	}
	parts := strings.Split(s, "&")
	n := 0
	for i, p := range parts {
		k, _, ok := strings.Cut(p, "=")
		key, err := url.QueryUnescape(k)
		if err != nil {
			key = k
		}
		if ok && credentialKey.MatchString(key) {
			parts[i] = k + "=" + redacted
			n++
		}
	}
	if n == 0 {
		return s, 0
	}
	return strings.Join(parts, "&"), n
}
