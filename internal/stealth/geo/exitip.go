package geo

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/stealth/proxy"
)

// DefaultEchoEndpoints answer a GET with the caller's public IP as plain
// text. They only ever see the exit address.
var DefaultEchoEndpoints = []string{"https://api.ipify.org", "https://checkip.amazonaws.com"}

// maxEchoBody caps an echo answer.
const maxEchoBody = 4096

// ExitIPOptions configure ExitIP. The zero value uses the defaults.
type ExitIPOptions struct {
	// Endpoints are tried in order until one answers with an address.
	// Empty means DefaultEchoEndpoints. Each answers a GET with exactly one
	// address, as plain text (surrounding white space allowed) or as a JSON
	// object whose "ip" field holds it.
	Endpoints []string
	// Timeout bounds each endpoint. Default 15s.
	Timeout time.Duration
	// TLSConfig verifies https endpoints; nil uses the system roots.
	TLSConfig *tls.Config
}

// ExitIP learns the public address traffic leaves from, by asking an echo
// endpoint over connections opened with dial. Pass the session upstream's
// DialContext (proxy.Upstream.DialContext) so the request goes through the
// proxy, with the endpoint's name resolved by the proxy; a nil dial connects
// directly and yields the host's own address.
//
// The request carries no User-Agent or other identifying header, uses a
// fresh connection, follows no redirect, and reads at most 4 KiB; a longer
// answer is refused. The answer must be a single public address (the same
// check as LookupCountry, after unmapping IPv4-mapped, NAT64 and 6to4
// forms); anything else is an error (CodeExitIP, ErrExitIP). Error texts
// show endpoints as scheme://host/path only.
func ExitIP(ctx context.Context, dial proxy.DialFunc, opts ExitIPOptions) (netip.Addr, error) {
	endpoints := opts.Endpoints
	if len(endpoints) == 0 {
		endpoints = DefaultEchoEndpoints
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	if dial == nil {
		d := &net.Dialer{}
		dial = d.DialContext
	}
	var errs []error
	for _, ep := range endpoints {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		ip, err := askEcho(ctx, dial, ep, timeout, opts.TLSConfig)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", redact(ep), err))
			continue
		}
		return ip, nil
	}
	cause := errors.Join(append([]error{ErrExitIP}, errs...)...)
	return netip.Addr{}, action.Wrap(cause, CodeExitIP, "could not learn the public exit address: "+errors.Join(errs...).Error(),
		"Check that the proxy works and can reach the IP echo endpoints, or give the location explicitly.")
}

func askEcho(ctx context.Context, dial proxy.DialFunc, endpoint string, timeout time.Duration, tlsConf *tls.Config) (netip.Addr, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return netip.Addr{}, errors.New("not an absolute http or https URL")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tr := &http.Transport{
		Proxy:               nil,
		DialContext:         dial, // names go to the dialer unresolved
		TLSClientConfig:     tlsConf,
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: timeout,
	}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return netip.Addr{}, cleanURLError(endpoint, err)
	}
	// Present but empty: net/http then sends no User-Agent at all.
	req.Header["User-Agent"] = []string{""}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return netip.Addr{}, cleanURLError(endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return netip.Addr{}, fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxEchoBody+1))
	if err != nil {
		return netip.Addr{}, cleanURLError(endpoint, err)
	}
	if len(body) > maxEchoBody {
		return netip.Addr{}, fmt.Errorf("answer longer than %d bytes", maxEchoBody)
	}
	ip, err := parseEcho(body)
	if err != nil {
		return netip.Addr{}, err
	}
	if e := checkPublic(normalizeAddr(ip)); e != nil {
		return netip.Addr{}, fmt.Errorf("the answer is a %s address", e.Reason)
	}
	return ip.Unmap(), nil
}

// parseEcho accepts one address as plain text, or a JSON object with an
// "ip" string field holding one address.
func parseEcho(body []byte) (netip.Addr, error) {
	s := strings.TrimSpace(string(body))
	if strings.HasPrefix(s, "{") {
		var j struct {
			IP *string `json:"ip"`
		}
		if err := json.Unmarshal([]byte(s), &j); err != nil || j.IP == nil {
			return netip.Addr{}, errors.New("the answer is JSON without an \"ip\" string")
		}
		s = *j.IP
	}
	ip, err := netip.ParseAddr(s)
	if err != nil || ip.Zone() != "" {
		return netip.Addr{}, errors.New("the answer is not a single IP address")
	}
	return ip, nil
}
