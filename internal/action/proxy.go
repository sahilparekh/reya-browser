package action

import "fmt"

// Error codes of a session's upstream proxy. Every proxy named in their messages is masked
// (scheme://***@host:port): no message carries a credential.
const (
	// CodeProxyInvalid: the proxy setting cannot be used (not a proxy URL, credentials written
	// out instead of named, a secret that is missing or out of scope).
	CodeProxyInvalid Code = "PROXY_INVALID"
	// CodeProxyAuthFailed: the proxy rejected the credentials, or asked for some and none were
	// given.
	CodeProxyAuthFailed Code = "PROXY_AUTH_FAILED"
	// CodeProxyUnreachable: the proxy could not be reached, dropped the connection or did not
	// answer in time.
	CodeProxyUnreachable Code = "PROXY_UNREACHABLE"
	// CodeProxyCheckFailed: the proxy answered, but the start-up check request through it
	// failed (the proxy refused the check's site, or the site answered with an error).
	CodeProxyCheckFailed Code = "PROXY_CHECK_FAILED"
)

// ProxyCodes lists the proxy codes, for documentation and tests.
var ProxyCodes = []Code{CodeProxyInvalid, CodeProxyAuthFailed, CodeProxyUnreachable, CodeProxyCheckFailed}

// ProxyInvalid reports a proxy setting that cannot be used. what says why, without values.
func ProxyInvalid(what string) *Error {
	return New(CodeProxyInvalid, "the proxy setting cannot be used: "+what,
		"Give the proxy as scheme://host:port and its credentials as the name of a secret (proxy_secret), or as <secret>NAME</secret> placeholders in the URL; never the values.")
}

// ProxyAuthFailed reports credentials the proxy refused. proxy is the masked URL.
func ProxyAuthFailed(proxy string) *Error {
	return New(CodeProxyAuthFailed, fmt.Sprintf("the proxy %s rejected the credentials; the session was not started", proxy),
		"Ask the user to check the proxy's username and password in the secret, then create the session again.")
}

// ProxyUnreachable reports a proxy that could not be reached. proxy is the masked URL; why says
// what happened (no credentials).
func ProxyUnreachable(proxy, why string) *Error {
	return New(CodeProxyUnreachable, fmt.Sprintf("the proxy %s could not be reached (%s); the session was not started", proxy, why),
		"Check the proxy's host and port, and that it is running; then create the session again, or create it without a proxy.")
}

// ProxyCheckFailed reports a start-up check request that failed through a working proxy.
func ProxyCheckFailed(proxy, why string) *Error {
	return New(CodeProxyCheckFailed, fmt.Sprintf("a check request through the proxy %s failed (%s); the session was not started", proxy, why),
		"The proxy may block the check's site; ask the user to set proxy.check_url to a site it allows, or proxy.check to warn.")
}
