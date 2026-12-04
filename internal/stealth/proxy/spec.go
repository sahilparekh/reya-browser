package proxy

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Spec is an upstream proxy as a person or an agent configures it: the
// proxy's scheme and address, and its credentials only as the names of the
// secrets that hold them. A Spec carries no secret value, so it can be
// stored, logged and echoed (print it with String, which masks the user
// info anyway).
type Spec struct {
	// Scheme is http, https, socks5 or socks5h.
	Scheme Scheme
	// Addr is the proxy's host:port, with the scheme's default port filled
	// in.
	Addr string
	// UserInfo is the credentials part as written: empty, one placeholder
	// whose secret holds "user:password" (or is a basic_auth secret), or a
	// placeholder for the user and one for the password separated by ':'.
	UserInfo string
}

// placeholderInfo is the only user info a Spec accepts: <secret>NAME</secret>,
// optionally followed by :<secret>NAME</secret>.
var placeholderInfo = regexp.MustCompile(`^<secret>[^<>:@/\s]{1,128}</secret>(:<secret>[^<>:@/\s]{1,128}</secret>)?$`)

// ErrLiteralCredentials reports a proxy URL that carries credentials as plain
// text instead of secret placeholders.
var ErrLiteralCredentials = errors.New("proxy: credentials in a proxy URL must be <secret>NAME</secret> placeholders, never the values")

// ParseSpec parses a proxy URL such as http://proxy.example:8080,
// socks5://proxy.example:1080 or
// http://<secret>PROXY_USER</secret>:<secret>PROXY_PASS</secret>@proxy.example:8080.
// Credentials written out as text are refused with ErrLiteralCredentials, and
// no error quotes them. "direct" is refused: it is a test route, not a proxy.
func ParseSpec(raw string) (Spec, error) {
	raw = strings.TrimSpace(raw)
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok || scheme == "" || rest == "" {
		return Spec{}, fmt.Errorf("proxy: %q is not a proxy URL such as http://host:port or socks5://host:port", MaskURL(raw))
	}
	info, hostport := "", rest
	// Placeholders contain '/', so the last '@' ends the user info.
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		info, hostport = rest[:at], rest[at+1:]
		if info == "" {
			return Spec{}, fmt.Errorf("proxy: %q has an empty user info", MaskURL(raw))
		}
		if !placeholderInfo.MatchString(info) {
			return Spec{}, ErrLiteralCredentials
		}
	}
	u, err := ParseUpstream(strings.ToLower(scheme) + "://" + hostport)
	if err != nil {
		return Spec{}, err
	}
	if u.Scheme() == SchemeDirect {
		return Spec{}, errors.New(`proxy: "direct" is not a proxy`)
	}
	return Spec{Scheme: u.Scheme(), Addr: u.Addr(), UserInfo: info}, nil
}

// HasCredentials reports whether the spec names secrets for credentials.
func (s Spec) HasCredentials() bool { return s.UserInfo != "" }

// Template returns the URL with its placeholders, the form ParseSpec takes
// back. It holds secret names, never values; outputs show String instead.
func (s Spec) Template() string {
	if s.UserInfo == "" {
		return string(s.Scheme) + "://" + s.Addr
	}
	return string(s.Scheme) + "://" + s.UserInfo + "@" + s.Addr
}

// String returns the URL with the user info masked.
func (s Spec) String() string { return MaskURL(s.Template()) }

// Origin is the origin the credentials are sent to, for scoping the secrets
// that hold them: https for an https proxy, http otherwise (a plain http or
// SOCKS5 proxy receives them unencrypted).
func (s Spec) Origin() string {
	if s.Scheme == SchemeHTTPS {
		return "https://" + s.Addr
	}
	return "http://" + s.Addr
}

// Upstream builds the upstream with the resolved credentials (ignored when
// the spec has none).
func (s Spec) Upstream(username, password string, opts ...UpstreamOption) (*Upstream, error) {
	if s.UserInfo != "" {
		opts = append(opts, WithCredentials(username, password))
	}
	return ParseUpstream(string(s.Scheme)+"://"+s.Addr, opts...)
}
