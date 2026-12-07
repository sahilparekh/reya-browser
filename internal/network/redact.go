package network

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/url"
	"regexp"
	"strings"
)

// Masker hides secret values (and their common encodings) in text. The
// vault's mask table implements it. Implementations must be safe for
// concurrent use.
type Masker interface {
	MaskString(s string) string
	MaskBytes(b []byte) []byte
}

// Redactor rewrites captured data before it is stored. Each method returns
// the rewritten value and how many values it hid. Implementations must be
// safe for concurrent use and must never log what they are given.
type Redactor interface {
	// URL redacts a request URL (sensitive query parameters, secrets).
	URL(u string) (string, int)
	// Header redacts one header value.
	Header(name, value string) (string, int)
	// Body redacts a body. contentType is the Content-Type (with parameters,
	// for multipart) or the response MIME type; u is the request URL.
	Body(contentType, u string, b []byte) ([]byte, int)
	// Text redacts free text: log lines, frame payloads.
	Text(s string) (string, int)
}

// Redacted replaces a hidden value.
const Redacted = "[redacted]"

// RedactRules adjust the default rules.
type RedactRules struct {
	// AddHeaders and RemoveHeaders adjust the headers whose values are hidden.
	AddHeaders, RemoveHeaders []string
	// AddKeys and RemoveKeys adjust the query parameters, form fields,
	// multipart fields and JSON keys whose values are hidden.
	AddKeys, RemoveKeys []string
	// DisableDefaults starts from empty lists instead of the defaults.
	DisableDefaults bool
}

// DefaultRedactHeaders are the headers whose values are hidden by default.
// For authorization headers the scheme is kept; for cookies, the names and
// attributes are kept.
var DefaultRedactHeaders = []string{
	"authorization", "proxy-authorization", "cookie", "set-cookie",
	"x-api-key", "x-auth-token", "x-csrf-token", "x-xsrf-token", "x-amz-security-token",
}

// DefaultRedactKeys are the parameter and JSON key names whose values are
// hidden by default (case-insensitive). "code" is hidden only on OAuth-style
// paths (/callback, /oauth, /authorize).
var DefaultRedactKeys = []string{
	"password", "passwd", "pwd", "secret", "token", "access_token", "refresh_token", "id_token",
	"client_secret", "api_key", "apikey", "otp", "code", "sig", "signature", "x-amz-signature",
}

// maxJSONDepth bounds JSON nesting the strict rewriter walks; deeper
// documents go through the lexical pass.
const maxJSONDepth = 512

type ruleRedactor struct {
	headers map[string]bool
	keys    map[string]bool
	masker  Masker
}

// NewRedactor returns the rule-based Redactor. m, if not nil, runs first on
// every value.
func NewRedactor(rules RedactRules, m Masker) Redactor {
	r := &ruleRedactor{headers: map[string]bool{}, keys: map[string]bool{}, masker: m}
	if !rules.DisableDefaults {
		for _, h := range DefaultRedactHeaders {
			r.headers[h] = true
		}
		for _, k := range DefaultRedactKeys {
			r.keys[k] = true
		}
	}
	for _, h := range rules.AddHeaders {
		r.headers[strings.ToLower(strings.TrimSpace(h))] = true
	}
	for _, h := range rules.RemoveHeaders {
		delete(r.headers, strings.ToLower(strings.TrimSpace(h)))
	}
	for _, k := range rules.AddKeys {
		r.keys[strings.ToLower(strings.TrimSpace(k))] = true
	}
	for _, k := range rules.RemoveKeys {
		delete(r.keys, strings.ToLower(strings.TrimSpace(k)))
	}
	return r
}

func (r *ruleRedactor) maskString(s string) (string, int) {
	if r.masker == nil || s == "" {
		return s, 0
	}
	out := r.masker.MaskString(s)
	if out != s {
		return out, 1
	}
	return s, 0
}

func (r *ruleRedactor) maskBytes(b []byte) ([]byte, int) {
	if r.masker == nil || len(b) == 0 {
		return b, 0
	}
	out := r.masker.MaskBytes(b)
	if !bytes.Equal(out, b) {
		return out, 1
	}
	return b, 0
}

// Text masks free text and redacts every URL found in it.
func (r *ruleRedactor) Text(s string) (string, int) {
	s, n := r.maskString(s)
	if !strings.Contains(s, "://") {
		return s, n
	}
	k := 0
	out := urlInText.ReplaceAllStringFunc(s, func(u string) string {
		v, c := r.redactURL(u)
		k += c
		return v
	})
	return out, n + k
}

// urlInText finds absolute URLs in free text.
var urlInText = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.\-]*://[^\s"'<>\x60]+`)

func (r *ruleRedactor) URL(u string) (string, int) {
	u, n := r.maskString(u)
	v, k := r.redactURL(u)
	return v, n + k
}

// redactURL hides userinfo, sensitive query parameters and sensitive
// fragment parameters, including the query of a fragment route such as
// "#/callback?access_token=…".
func (r *ruleRedactor) redactURL(u string) (string, int) {
	n := 0
	if i := strings.Index(u, "://"); i >= 0 {
		rest := u[i+3:]
		end := strings.IndexAny(rest, "/?#")
		if end < 0 {
			end = len(rest)
		}
		if at := strings.LastIndexByte(rest[:end], '@'); at >= 0 {
			u = u[:i+3] + Redacted + "@" + rest[at+1:]
			n++
		}
	}
	base, frag, hasFrag := strings.Cut(u, "#")
	path, query, hasQuery := strings.Cut(base, "?")
	if hasQuery {
		q, k := r.redactPairs(query, path)
		n += k
		base = path + "?" + q
	}
	if hasFrag {
		// Fragments carry tokens in implicit OAuth flows, either as pairs or
		// as the query of a client-side route.
		route, fq, routed := strings.Cut(frag, "?")
		if routed {
			q, k := r.redactPairs(fq, route)
			n += k
			frag = route + "?" + q
		} else {
			f, k := r.redactPairs(frag, path)
			n += k
			frag = f
		}
		return base + "#" + frag, n
	}
	return base, n
}

// keySensitive reports whether a parameter or JSON key is hidden. u gives
// the path for the "code" rule.
func (r *ruleRedactor) keySensitive(key, u string) bool {
	k := strings.ToLower(key)
	if !r.keys[k] {
		return false
	}
	if k == "code" {
		return isAuthPath(u)
	}
	return true
}

func isAuthPath(u string) bool {
	p := strings.ToLower(u)
	if _, rest, ok := strings.Cut(p, "://"); ok {
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			p = rest[i:]
		} else {
			p = ""
		}
	}
	p, _, _ = strings.Cut(p, "?")
	return strings.Contains(p, "/callback") || strings.Contains(p, "/oauth") || strings.Contains(p, "/authorize")
}

// redactPairs hides the values of sensitive keys in a&b=c form, keeping the
// order and encoding of everything else.
func (r *ruleRedactor) redactPairs(s, u string) (string, int) {
	if s == "" {
		return s, 0
	}
	parts := strings.Split(s, "&")
	n := 0
	for i, p := range parts {
		k, _, hasVal := strings.Cut(p, "=")
		key, err := url.QueryUnescape(k)
		if err != nil {
			key = k
		}
		if hasVal && r.keySensitive(key, u) {
			parts[i] = k + "=" + Redacted
			n++
		}
	}
	if n == 0 {
		return s, 0
	}
	return strings.Join(parts, "&"), n
}

func (r *ruleRedactor) Header(name, value string) (string, int) {
	lname := strings.ToLower(name)
	if lname == "cookie" && r.headers[lname] {
		// A request's cookies: the values are taken out first and what is left is masked, so
		// that a label can stand only where the log shows text (shownCookie tells that text,
		// and the recorder has it judged before anything is stored).
		_, n := r.maskString(value)
		out, _ := r.maskString(redactCookie(value))
		return out, n + 1
	}
	value, n := r.maskString(value)
	if !r.headers[lname] {
		if urlHeaders[lname] {
			v, k := r.urlHeader(lname, value)
			return v, n + k
		}
		return value, n
	}
	switch lname {
	case "authorization", "proxy-authorization":
		return redactAuthorization(value), n + 1
	case "set-cookie":
		lines := strings.Split(value, "\n")
		for i, l := range lines {
			lines[i] = redactSetCookie(l)
		}
		return strings.Join(lines, "\n"), n + 1
	}
	return Redacted, n + 1
}

// urlHeaders carry URLs; their sensitive parameters and userinfo are hidden.
var urlHeaders = map[string]bool{
	"location": true, "referer": true, "content-location": true, "origin": true, "link": true, "refresh": true,
}

func (r *ruleRedactor) urlHeader(lname, value string) (string, int) {
	switch lname {
	case "link":
		// <url>; rel=next, <url>; rel=prev
		if !strings.Contains(value, "<") {
			return r.redactURL(value)
		}
		n := 0
		var b strings.Builder
		rest := value
		for {
			i := strings.IndexByte(rest, '<')
			if i < 0 {
				break
			}
			j := strings.IndexByte(rest[i:], '>')
			if j < 0 {
				break
			}
			v, k := r.redactURL(rest[i+1 : i+j])
			n += k
			b.WriteString(rest[:i+1])
			b.WriteString(v)
			b.WriteByte('>')
			rest = rest[i+j+1:]
		}
		b.WriteString(rest)
		return b.String(), n
	case "refresh":
		// 5; url=https://…
		if i := strings.Index(strings.ToLower(value), "url="); i >= 0 {
			v, k := r.redactURL(value[i+4:])
			return value[:i+4] + v, k
		}
		return r.redactURL(value)
	}
	return r.redactURL(value)
}

// authSchemes are kept in Authorization values; anything else is hidden
// whole, since a scheme-less value is all credential.
var authSchemes = map[string]bool{
	"bearer": true, "basic": true, "digest": true, "negotiate": true, "ntlm": true, "token": true,
	"apikey": true, "api-key": true, "hoba": true, "mutual": true, "oauth": true, "dpop": true,
	"sharedkey": true, "sharedkeylite": true, "signature": true, "vapid": true, "scram-sha-256": true,
	"scram-sha-1": true, "gssapi": true, "kerberos": true, "jwt": true, "sso": true,
}

func redactAuthorization(value string) string {
	lines := strings.Split(value, "\n")
	for i, l := range lines {
		scheme, rest, ok := strings.Cut(strings.TrimSpace(l), " ")
		ls := strings.ToLower(scheme)
		if ok && strings.TrimSpace(rest) != "" && (authSchemes[ls] || strings.HasPrefix(ls, "aws4-")) {
			lines[i] = scheme + " " + Redacted
		} else {
			lines[i] = Redacted
		}
	}
	return strings.Join(lines, "\n")
}

// redactCookie keeps cookie names: "a=1; b=2" becomes "a=[redacted]; b=[redacted]".
func redactCookie(v string) string {
	parts := strings.Split(v, ";")
	for i, p := range parts {
		name, _, ok := strings.Cut(p, "=")
		if ok {
			parts[i] = name + "=" + Redacted
		} else if strings.TrimSpace(p) != "" {
			parts[i] = Redacted
		}
	}
	return strings.Join(parts, ";")
}

// shownCookie returns what red leaves readable of a Cookie request header, before it is
// masked: the names of the cookies under the default rules. A Redactor that does not say
// leaves all of it.
func shownCookie(red Redactor, v string) string {
	if s, ok := red.(interface{ shownCookie(string) string }); ok {
		return s.shownCookie(v)
	}
	return v
}

func (r *ruleRedactor) shownCookie(v string) string {
	if !r.headers["cookie"] {
		return v
	}
	return redactCookie(v)
}

// redactSetCookie keeps the name and the attributes of one Set-Cookie line.
func redactSetCookie(line string) string {
	first, attrs, hasAttrs := strings.Cut(line, ";")
	name, _, ok := strings.Cut(first, "=")
	out := Redacted
	if ok {
		out = name + "=" + Redacted
	}
	if hasAttrs {
		out += ";" + attrs
	}
	return out
}

func (r *ruleRedactor) Body(contentType, u string, b []byte) ([]byte, int) {
	b, n := r.maskBytes(b)
	mt, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		mt = strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	}
	plain := mt == "" || strings.HasPrefix(mt, "text/plain")
	switch {
	case isJSONType(mt) || plain && looksJSON(b):
		out, k := r.redactJSON(b, u)
		return out, n + k
	case mt == "application/x-www-form-urlencoded" || plain && looksForm(b):
		s, k := r.redactPairs(string(b), u)
		if k == 0 {
			return b, n
		}
		return []byte(s), n + k
	case mt == "multipart/form-data" && params["boundary"] != "":
		out, k := r.redactMultipart(b, params["boundary"], u)
		return out, n + k
	}
	return b, n
}

func isJSONType(mt string) bool {
	switch mt {
	case "application/json", "text/json", "application/x-ndjson", "application/ndjson", "application/jsonl",
		"application/x-jsonlines", "application/json-seq", "application/graphql":
		return true
	}
	return strings.HasSuffix(mt, "+json") || strings.HasSuffix(mt, "+ndjson")
}

var utf8BOM = []byte("\xef\xbb\xbf")

func looksJSON(b []byte) bool {
	t := bytes.TrimLeft(bytes.TrimPrefix(b, utf8BOM), " \t\r\n")
	return len(t) > 0 && (t[0] == '{' || t[0] == '[')
}

// looksForm reports whether b is shaped like k=v&k=v.
func looksForm(b []byte) bool {
	t := bytes.TrimSpace(b)
	if len(t) == 0 || len(t) > 1<<20 || bytes.ContainsAny(t, " \t\r\n{}<>\"") {
		return false
	}
	for _, p := range bytes.Split(t, []byte("&")) {
		if len(p) == 0 {
			continue
		}
		k, _, ok := bytes.Cut(p, []byte("="))
		if !ok || len(k) == 0 {
			return false
		}
	}
	return true
}

// redactJSON hides the values of sensitive keys at any depth, keeping key
// order. The input is returned unchanged when nothing is hidden.
//
// A body that is not exactly one JSON value (truncated, trailing data,
// NDJSON, too deep, JavaScript-style) goes through a lexical key/value pass
// instead, so malformed input is never returned unredacted.
func (r *ruleRedactor) redactJSON(b []byte, u string) ([]byte, int) {
	bom := bytes.HasPrefix(b, utf8BOM)
	body := bytes.TrimPrefix(b, utf8BOM)
	out, n, ok := r.strictJSON(body, u)
	if !ok {
		out, n = r.lexicalJSON(body, u)
	}
	if n == 0 {
		return b, 0
	}
	if bom {
		out = append(append([]byte{}, utf8BOM...), out...)
	}
	return out, n
}

func (r *ruleRedactor) strictJSON(b []byte, u string) ([]byte, int, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	w := &jsonRewriter{dec: dec, r: r, u: u}
	if err := w.value(0, false); err != nil {
		return nil, 0, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, 0, false // trailing data: not one JSON value
	}
	return w.out.Bytes(), w.n, true
}

// lexicalJSON hides the value after every sensitive key in JSON-like text:
// quoted ("k" or 'k') or bare (k) keys followed by ':'. A value is a quoted
// string, a bracketed container (matched while skipping strings) or a
// scalar up to the next ',', '}', ']' or newline; an unterminated one runs
// to the end of the input.
func (r *ruleRedactor) lexicalJSON(b []byte, u string) ([]byte, int) {
	var out []byte
	n, last, i := 0, 0, 0
	for i < len(b) {
		c := b[i]
		var key string
		var end int
		switch {
		case c == '"' || c == '\'':
			end = skipString(b, i)
			raw := b[i:end]
			key = string(bytes.Trim(raw, string(c)))
			if c == '"' {
				var k string
				if json.Unmarshal(raw, &k) == nil {
					key = k
				}
			}
		case isIdentStart(c):
			end = i + 1
			for end < len(b) && isIdentPart(b[end]) {
				end++
			}
			key = string(b[i:end])
		default:
			i++
			continue
		}
		j := end
		for j < len(b) && isSpace(b[j]) {
			j++
		}
		if j >= len(b) || b[j] != ':' || !r.keySensitive(key, u) {
			i = end
			continue
		}
		j++
		for j < len(b) && isSpace(b[j]) {
			j++
		}
		// Redact the value; in broken input such as "k":"v":"w" the value
		// may itself be a key, so a value followed by ':' takes the next
		// value with it.
		for {
			vend := skipValue(b, j)
			out = append(out, b[last:j]...)
			out = append(out, '"')
			out = append(out, Redacted...)
			out = append(out, '"')
			last, i = vend, vend
			n++
			k := vend
			for k < len(b) && isSpace(b[k]) {
				k++
			}
			if vend == j || k >= len(b) || b[k] != ':' || b[j] == '{' || b[j] == '[' {
				break
			}
			j = k + 1
			for j < len(b) && isSpace(b[j]) {
				j++
			}
		}
	}
	if n == 0 {
		return b, 0
	}
	return append(out, b[last:]...), n
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }
func isIdentStart(c byte) bool {
	return c == '_' || c == '$' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}
func isIdentPart(c byte) bool { return isIdentStart(c) || c == '-' || c >= '0' && c <= '9' }

// skipString returns the index after the string that starts at b[i] (a
// quote), or len(b) when it is unterminated.
func skipString(b []byte, i int) int {
	q := b[i]
	for j := i + 1; j < len(b); j++ {
		switch b[j] {
		case '\\':
			j++
		case q:
			return j + 1
		case '\n':
			if q == '\'' {
				return j
			}
		}
	}
	return len(b)
}

// skipValue returns the index after the value that starts at b[i].
func skipValue(b []byte, i int) int {
	if i >= len(b) {
		return i
	}
	switch b[i] {
	case '"', '\'':
		return skipString(b, i)
	case '{', '[':
		depth := 0
		for j := i; j < len(b); j++ {
			switch b[j] {
			case '"', '\'':
				j = skipString(b, j) - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return j + 1
				}
			}
		}
		return len(b)
	}
	j := i
	for j < len(b) && b[j] != ',' && b[j] != '}' && b[j] != ']' && b[j] != '\n' && b[j] != ';' {
		j++
	}
	return j
}

type jsonRewriter struct {
	dec *json.Decoder
	r   *ruleRedactor
	u   string
	out bytes.Buffer
	n   int
}

var errTooDeep = errors.New("json too deep")

// value copies one JSON value; with hide, it consumes the value and writes
// the redaction marker instead.
func (w *jsonRewriter) value(depth int, hide bool) error {
	if depth > maxJSONDepth {
		return errTooDeep
	}
	tok, err := w.dec.Token()
	if err != nil {
		return err
	}
	if hide {
		w.writeScalar(Redacted)
		w.n++
		if d, ok := tok.(json.Delim); ok {
			return w.skip(d, depth)
		}
		return nil
	}
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			w.out.WriteByte('{')
			first := true
			for w.dec.More() {
				kt, err := w.dec.Token()
				if err != nil {
					return err
				}
				key, ok := kt.(string)
				if !ok {
					return errors.New("json key is not a string")
				}
				if !first {
					w.out.WriteByte(',')
				}
				first = false
				w.writeScalar(key)
				w.out.WriteByte(':')
				if err := w.value(depth+1, w.r.keySensitive(key, w.u)); err != nil {
					return err
				}
			}
			if _, err := w.dec.Token(); err != nil {
				return err
			}
			w.out.WriteByte('}')
		case '[':
			w.out.WriteByte('[')
			first := true
			for w.dec.More() {
				if !first {
					w.out.WriteByte(',')
				}
				first = false
				if err := w.value(depth+1, false); err != nil {
					return err
				}
			}
			if _, err := w.dec.Token(); err != nil {
				return err
			}
			w.out.WriteByte(']')
		default:
			return errors.New("unexpected json delimiter")
		}
	default:
		w.writeScalar(v)
	}
	return nil
}

// skip consumes the rest of a container whose opening delimiter was read.
func (w *jsonRewriter) skip(open json.Delim, depth int) error {
	if open != '{' && open != '[' {
		return errors.New("unexpected json delimiter")
	}
	level := 1
	for level > 0 {
		tok, err := w.dec.Token()
		if err != nil {
			return err
		}
		if d, ok := tok.(json.Delim); ok {
			if d == '{' || d == '[' {
				level++
				if depth+level > maxJSONDepth {
					return errTooDeep
				}
			} else {
				level--
			}
		}
	}
	return nil
}

func (w *jsonRewriter) writeScalar(v any) {
	if n, ok := v.(json.Number); ok {
		w.out.WriteString(n.String())
		return
	}
	enc := json.NewEncoder(&w.out)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	// Encode appends a newline.
	if l := w.out.Len(); l > 0 && w.out.Bytes()[l-1] == '\n' {
		w.out.Truncate(l - 1)
	}
}

// redactMultipart hides the contents of sensitive fields of a
// multipart/form-data body, keeping everything else byte for byte.
func (r *ruleRedactor) redactMultipart(b []byte, boundary, u string) ([]byte, int) {
	delim := []byte("--" + boundary)
	parts := bytes.Split(b, delim)
	n := 0
	for i := 1; i < len(parts); i++ {
		p := parts[i]
		hdrEnd := bytes.Index(p, []byte("\r\n\r\n"))
		if hdrEnd < 0 {
			continue
		}
		name := multipartName(p[:hdrEnd])
		if name == "" || !r.keySensitive(name, u) {
			continue
		}
		contentStart := hdrEnd + 4
		contentEnd := len(p)
		if bytes.HasSuffix(p, []byte("\r\n")) {
			contentEnd -= 2
		}
		if contentEnd < contentStart {
			continue
		}
		np := make([]byte, 0, contentStart+len(Redacted)+2)
		np = append(np, p[:contentStart]...)
		np = append(np, Redacted...)
		np = append(np, p[contentEnd:]...)
		parts[i] = np
		n++
	}
	if n == 0 {
		return b, 0
	}
	return bytes.Join(parts, delim), n
}

func multipartName(hdr []byte) string {
	for _, line := range strings.Split(string(hdr), "\r\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "content-disposition") {
			continue
		}
		_, params, err := mime.ParseMediaType(strings.TrimSpace(v))
		if err != nil {
			return ""
		}
		return params["name"]
	}
	return ""
}

// renderMask applies m to s for results, catching secrets stored after
// ingest.
func renderMask(m Masker, s string) string {
	if m == nil || s == "" {
		return s
	}
	return m.MaskString(s)
}
