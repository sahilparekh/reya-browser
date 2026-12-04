// Package proxy runs the per-session local forwarder that sits between a
// browser and its upstream proxy.
//
// Chrome's --proxy-server flag takes no credentials, and Chrome cannot
// authenticate to a SOCKS5 proxy at all. Answering proxy auth challenges over
// the DevTools protocol would keep request interception switched on, which is
// both slow and visible. So each proxied session gets its own Forwarder: an
// unauthenticated HTTP proxy on a random loopback port that Chrome is pointed
// at, which in turn authenticates to the real upstream:
//
//	Chrome --proxy-server=http://127.0.0.1:<port>
//	   -> Forwarder (this package, one per session, loopback only)
//	   -> Upstream (http, https, socks5 with credentials)
//	   -> internet
//
// What the forwarder guarantees:
//
//   - It handles CONNECT tunnels (HTTPS, WSS) and absolute-URI plain HTTP
//     requests. It never terminates TLS, so the browser's TLS handshake
//     reaches the origin untouched.
//   - Target hostnames are passed to the upstream as names and are never
//     looked up locally (no DNS leak). Only the upstream proxy's own address
//     is dialed from this process. The "direct" upstream, meant for tests,
//     is the one exception.
//   - Plain HTTP requests are forwarded with their header lines verbatim
//     (same order, same case). Only hop-by-hop headers are removed; nothing
//     identifying (Via, X-Forwarded-For, Forwarded, a default User-Agent) is
//     ever added, and any Proxy-Authorization the browser sends is dropped.
//   - An upstream 407 is never relayed to the browser, because the browser
//     would show an auth prompt; it becomes a 502 with a neutral body.
//   - Upstream credentials never appear in String(), %v/%+v/%#v, slog output
//     or error messages: every printed form is scheme://host:port with the
//     user info replaced by "***".
//
// Access guard and its limit: the listener binds to a loopback address on an
// OS-chosen port, refuses any peer whose address is not loopback, and can run
// an extra AllowPeer check. That keeps the port off the network, but it
// cannot tell one local process from another: any program on the same host
// (or network namespace) that finds the port can send traffic through the
// upstream. It still never learns the credentials. Hosts that run untrusted
// local code should isolate sessions with network namespaces or containers.
//
// Pools pick an upstream per session (sticky, round robin or random), can
// put a per-session id into the proxy username for providers that pin the
// exit IP that way, count consecutive failures with a cool-down, and offer a
// next member for rotation. Forwarder.SetUpstream swaps the upstream under a
// running forwarder without restarting the browser.
package proxy
