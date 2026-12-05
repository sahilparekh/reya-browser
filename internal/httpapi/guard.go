package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/tools"
)

// minTokenLen keeps guessable tokens out.
const minTokenLen = 16

// class is what a request's token allows.
type class int

const (
	classNone class = iota
	classAgent
	classOperator
	classAny // a route that takes either token
)

// tokens holds digests of the two tokens. Comparing digests of equal length in constant time
// says nothing about a token's length or contents.
type tokens struct {
	agent, operator [sha256.Size]byte
}

func newTokens(agent, operator string) (tokens, error) {
	switch {
	case len(agent) < minTokenLen:
		return tokens{}, fmt.Errorf("httpapi: the agent token must have at least %d characters", minTokenLen)
	case len(operator) < minTokenLen:
		return tokens{}, fmt.Errorf("httpapi: the operator token must have at least %d characters", minTokenLen)
	case subtle.ConstantTimeCompare([]byte(agent), []byte(operator)) == 1:
		return tokens{}, errors.New("httpapi: the agent and operator tokens must differ")
	}
	return tokens{agent: sha256.Sum256([]byte(agent)), operator: sha256.Sum256([]byte(operator))}, nil
}

// classify returns the class of the request's bearer token. Only the Authorization header is
// read: no cookies, no query parameters.
func (t tokens) classify(r *http.Request) class {
	v := r.Header.Values("Authorization")
	if len(v) != 1 {
		return classNone
	}
	scheme, tok, ok := strings.Cut(strings.TrimSpace(v[0]), " ")
	tok = strings.TrimSpace(tok)
	if !ok || !strings.EqualFold(scheme, "Bearer") || tok == "" {
		return classNone
	}
	d := sha256.Sum256([]byte(tok))
	a := subtle.ConstantTimeCompare(d[:], t.agent[:])
	o := subtle.ConstantTimeCompare(d[:], t.operator[:])
	switch {
	case a == 1:
		return classAgent
	case o == 1:
		return classOperator
	}
	return classNone
}

// authorize checks the request's token against the class a route takes. It writes the refusal
// and returns false when the token does not fit.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request, want class) (class, bool) {
	got := s.tokens.classify(r)
	switch {
	case got == classNone:
		s.write(w, r, fail(tools.CodeUnauthorized, "a valid bearer token is required",
			"Send Authorization: Bearer <token>, with the token from the service's token file."))
		return got, false
	case want == classAny || got == want:
		return got, true
	case want == classOperator:
		s.write(w, r, fail(CodeOperatorOnly, "this route takes the operator token",
			"Only the program that runs the service may use it; agents cannot."))
		return got, false
	default:
		s.write(w, r, fail(CodeAgentOnly, "this route takes the agent token", "Use the agent token for tool calls and reads."))
		return got, false
	}
}

// onUnixSocket reports whether the request came in on a Unix socket.
func onUnixSocket(r *http.Request) bool {
	a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	return ok && a.Network() == "unix"
}

// hostAllowed is the defence against DNS rebinding: a page on a hostile name that resolves to
// this machine still sends its own name as Host.
func (s *Server) hostAllowed(host string) bool {
	if host == "" {
		return false
	}
	name := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	}
	name = strings.ToLower(strings.TrimSuffix(strings.Trim(name, "[]"), "."))
	if name == "localhost" {
		return true
	}
	if ip := net.ParseIP(name); ip != nil && ip.IsLoopback() {
		return true
	}
	for _, a := range s.o.AllowedHosts {
		a = strings.ToLower(strings.TrimSpace(a))
		if a != "" && (a == strings.ToLower(host) || a == name) {
			return true
		}
	}
	return false
}

// originAllowed refuses requests a web page made: browsers send Origin on cross-origin requests
// and Sec-Fetch-Site on all of them; programs send neither.
func (s *Server) originAllowed(r *http.Request) bool {
	if o := r.Header.Values("Origin"); len(o) > 0 {
		return len(o) == 1 && o[0] != "null" && slices.Contains(s.o.AllowedOrigins, o[0])
	}
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "none":
		return true
	}
	return false
}

// readBody reads a JSON request body of at most limit bytes. An empty body is allowed without a
// content type; any other needs application/json. It writes the refusal and returns false when
// the body does not fit.
func (s *Server) readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	if r.ContentLength > limit {
		s.write(w, r, fail(CodeBodyTooLarge, fmt.Sprintf("the request body is over %d bytes", limit), "Send less."))
		return nil, false
	}
	if r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
		mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mt != "application/json" {
			s.write(w, r, fail(CodeUnsupportedMediaType, "the request body must be JSON", "Send Content-Type: application/json."))
			return nil, false
		}
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(bodyReadTimeout))
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	_ = rc.SetReadDeadline(time.Time{})
	if err != nil {
		clear(b)
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			s.write(w, r, fail(CodeBodyTooLarge, fmt.Sprintf("the request body is over %d bytes", limit), "Send less."))
		} else {
			s.write(w, r, fail(tools.CodeInvalidParams, "the request body could not be read", "Send the whole body."))
		}
		return nil, false
	}
	if len(b) > 0 {
		if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
			clear(b)
			s.write(w, r, fail(CodeUnsupportedMediaType, "the request body must be JSON", "Send Content-Type: application/json."))
			return nil, false
		}
	}
	return b, true
}
