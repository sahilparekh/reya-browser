package proxy

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Probe describes a health check request sent through an upstream.
type Probe struct {
	// URL is fetched through the upstream (http or https). An IP echo
	// service (plain text IP, or JSON with "ip" or "origin") also yields
	// the exit IP.
	URL string
	// TLSConfig verifies an https probe; nil uses the system roots.
	TLSConfig *tls.Config
	// Timeout bounds the whole check. Default 20s.
	Timeout time.Duration
}

// HealthResult is the outcome of one health check.
type HealthResult struct {
	Upstream   string        // masked
	OK         bool          // a 2xx answer came back through the upstream
	Latency    time.Duration // until the response head arrived
	StatusCode int
	ExitIP     string // set when the probe body is an IP echo
	Err        error  // nil when OK; wraps *UpstreamError for upstream failures
}

// CheckHealth fetches the probe URL through u. The probe's host is resolved
// by the upstream, like browser traffic. Each check uses a fresh connection.
func CheckHealth(ctx context.Context, u *Upstream, probe Probe) HealthResult {
	res := HealthResult{Upstream: u.String()}
	pu, err := url.Parse(probe.URL)
	if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
		res.Err = fmt.Errorf("proxy: probe URL %q must be an absolute http or https URL", MaskURL(probe.URL))
		return res
	}
	timeout := probe.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	tr := &http.Transport{
		Proxy: nil,
		// Every dial goes through the upstream, which receives host names
		// unresolved.
		DialContext:         u.DialContext,
		TLSClientConfig:     probe.TLSConfig,
		DisableKeepAlives:   true,
		ForceAttemptHTTP2:   false,
		TLSHandshakeTimeout: timeout,
	}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probe.URL, nil)
	if err != nil {
		res.Err = fmt.Errorf("proxy: probe request: %w", err)
		return res
	}
	// Present but empty: stops net/http from announcing itself as a Go client.
	req.Header["User-Agent"] = []string{""}
	start := time.Now()
	resp, err := tr.RoundTrip(req)
	if err != nil {
		res.Err = err
		var ue *UpstreamError
		if !errors.As(err, &ue) && ctx.Err() != nil {
			res.Err = &UpstreamError{Kind: ErrTimeout, Upstream: res.Upstream, Target: pu.Host, Err: err}
		}
		return res
	}
	defer resp.Body.Close()
	res.Latency = time.Since(start)
	res.StatusCode = resp.StatusCode
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		res.Err = fmt.Errorf("proxy: probe returned status %d", resp.StatusCode)
		return res
	}
	res.OK = true
	res.ExitIP = parseExitIP(body)
	return res
}

// parseExitIP accepts a bare IP or JSON with "ip" / "origin" (first entry
// of a comma list). Anything else yields "".
func parseExitIP(body []byte) string {
	s := strings.TrimSpace(string(body))
	if ip := net.ParseIP(s); ip != nil {
		return ip.String()
	}
	var j struct {
		IP     string `json:"ip"`
		Origin string `json:"origin"`
	}
	if json.Unmarshal(body, &j) != nil {
		return ""
	}
	for _, c := range []string{j.IP, j.Origin} {
		c, _, _ = strings.Cut(c, ",")
		if ip := net.ParseIP(strings.TrimSpace(c)); ip != nil {
			return ip.String()
		}
	}
	return ""
}

// Check runs CheckHealth against every member concurrently, records the
// outcomes in the pool's failure accounting, and returns results in pool
// order.
func (p *Pool) Check(ctx context.Context, probe Probe) []HealthResult {
	out := make([]HealthResult, len(p.members))
	var wg sync.WaitGroup
	for i, m := range p.members {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := CheckHealth(ctx, m.up, probe)
			out[i] = r
			var ue *UpstreamError
			switch {
			case r.Err == nil || !errors.As(r.Err, &ue):
				// Reached the probe (perhaps with a bad status): the
				// upstream itself works.
				p.Record(m.up, nil)
			default:
				p.Record(m.up, ue)
			}
			p.noteCheck(m.up, r)
		}()
	}
	wg.Wait()
	return out
}
