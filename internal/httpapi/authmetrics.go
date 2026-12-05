package httpapi

import (
	"github.com/sahilparekh/reya-browser/internal/metrics"
)

// authMetrics are the API's own metric families, written after the service's on /metrics.
// Their labels come from small fixed sets (refusal reasons, limiter scopes) or from the ids of
// API keys, of which at most apikey.MaxActive are active.
type authMetrics struct {
	reg         *metrics.Registry
	failures    *metrics.Counter
	keyRequests *metrics.Counter
	limited     *metrics.Counter
}

func newAuthMetrics(s *Server) *authMetrics {
	r := metrics.NewRegistry()
	m := &authMetrics{
		reg: r,
		failures: r.NewCounter("reya_api_auth_refused_total",
			"API requests refused before any route ran, by reason (missing, mismatch, unknown, malformed, revoked, expired, cidr, locked, remote_token, remote_operator, tls_required, rate_limited, store_unreadable).",
			"reason"),
		keyRequests: r.NewCounter("reya_api_key_requests_total", "API requests signed in with an API key, by key id.", "key"),
		limited:     r.NewCounter("reya_api_rate_limited_total", "Requests held back by a limiter: key (a key's budget), source (an address locked out), global (all refusals together).", "scope"),
	}
	r.NewGaugeFunc("reya_api_keys_active", "API keys that are neither revoked nor expired.", nil,
		func(emit func(float64, ...string)) {
			if s.o.Keys != nil {
				emit(float64(s.o.Keys.ActiveCount()))
			} else {
				emit(0)
			}
		})
	return m
}
