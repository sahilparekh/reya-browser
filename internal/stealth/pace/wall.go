package pace

import (
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// WallKind is what kind of wall a page is.
type WallKind string

// Wall kinds.
const (
	WallNone        WallKind = "none"
	WallChallenge   WallKind = "challenge"    // an interstitial check that may clear by itself
	WallCaptcha     WallKind = "captcha"      // a puzzle only a person should answer
	WallLogin       WallKind = "login_wall"   // the page wants a signed-in user
	WallBlock       WallKind = "block"        // the site refuses this visitor
	WallRateLimited WallKind = "rate_limited" // the site asks to slow down
)

// Next says what the caller should do about a verdict.
type Next string

// Next steps.
const (
	NextContinue Next = "continue" // no wall
	NextRecheck  Next = "recheck"  // wait Verdict.Grace, observe again, then hand off if still there
	NextHandoff  Next = "handoff"  // pause and ask a human (CAPTCHA, challenge that did not clear)
	NextLogin    Next = "login"    // ask a human to sign in (or use the stored-login flow)
	NextBackoff  Next = "backoff"  // stop requests to this site for Verdict.RetryAfter
	NextStop     Next = "stop"     // the site blocks this visitor; tell the human, do not retry
)

// Notice types.
const (
	NoticeBotWall   = "stealth.bot_wall"
	NoticeLoginWall = "stealth.login_wall"
)

// MaxRetryAfter caps Verdict.RetryAfter, like the pacer's default back-off
// cap: a server cannot park a session for days.
const MaxRetryAfter = 10 * time.Minute

// MaxText is how much of Observation.Text is examined.
const MaxText = 16 << 10

// longText is the length (in runes) above which a page reads like content
// rather than an interstitial, and wording evidence is halved.
const longText = 4000

// Observation is a compact view of the page after a navigation or action.
type Observation struct {
	// URL is the final main-frame URL.
	URL string `json:"url"`
	// RequestedURL is what the agent asked to open, when known. A sign-in
	// page is a login wall only when a different page was asked for.
	RequestedURL string `json:"requested_url,omitempty"`
	// Status is the main document's HTTP status (0 if unknown).
	Status int `json:"status,omitempty"`
	// Header holds a few response headers of the main document.
	Header http.Header `json:"header,omitempty"`
	Title  string      `json:"title,omitempty"`
	// Text is a sample of the visible text; only MaxText bytes are read.
	Text string `json:"text,omitempty"`
	// FrameURLs and ScriptURLs are the URLs of visible iframes and of scripts.
	FrameURLs  []string `json:"frame_urls,omitempty"`
	ScriptURLs []string `json:"script_urls,omitempty"`
	// PasswordField is true when a visible password input is on the page.
	PasswordField bool `json:"password_field,omitempty"`
	// Now is used to resolve a date-form Retry-After (zero: time.Now).
	Now time.Time `json:"-"`
	// Mask, if set, hides secrets in what evidence quotes from the page. It runs on the whole
	// text before it is shortened, since it recognises whole values only.
	Mask func(string) string `json:"-"`
}

// quote returns page text for evidence: masked whole, then cut to n runes.
func (o Observation) quote(s string, n int) string {
	if o.Mask != nil {
		s = o.Mask(s)
	}
	return clip(s, n)
}

// Verdict is the classification of one observation.
type Verdict struct {
	Kind WallKind `json:"kind"`
	// Vendor is the vendor family when a vendor signature matched.
	Vendor string `json:"vendor,omitempty"`
	// Confidence is in [0, 1]; walls are reported from Threshold up.
	Confidence float64 `json:"confidence"`
	// Evidence lists what matched, short and quotable.
	Evidence []string `json:"evidence,omitempty"`
	// Signatures are the IDs of the matched signatures.
	Signatures []string `json:"signatures,omitempty"`
	// Grace is how long to wait before re-checking a challenge that often
	// clears by itself.
	Grace time.Duration `json:"grace,omitempty"`
	// RetryAfter is the server's requested pause for a rate limit.
	RetryAfter time.Duration `json:"retry_after,omitempty"`
	Next       Next          `json:"next"`
}

// Wall reports whether the verdict is a wall.
func (v Verdict) Wall() bool { return v.Kind != WallNone && v.Kind != "" }

// kindPriority breaks ties between kinds with equal confidence.
var kindPriority = map[WallKind]int{WallCaptcha: 5, WallChallenge: 4, WallBlock: 3, WallRateLimited: 2, WallLogin: 1}

type group struct {
	kind     WallKind
	vendor   string
	product  float64 // prod(1-w) over non-text matches
	textMax  float64
	evidence []string
	ids      []string
	grace    time.Duration
}

func (g *group) add(s Signature, w float64, ev string) {
	if s.Field == FieldText {
		g.textMax = math.Max(g.textMax, w)
	} else {
		g.product *= 1 - w
	}
	g.evidence = append(g.evidence, ev)
	g.ids = append(g.ids, s.ID)
	g.grace = max(g.grace, s.Grace)
}

func (g *group) score() float64 { return 1 - g.product*(1-g.textMax) }

// Classify recognises walls. It only reports what it sees; it never acts on
// the page.
func Classify(o Observation) Verdict {
	text := o.Text
	if len(text) > MaxText {
		text = text[:MaxText]
		for !utf8.ValidString(text) && len(text) > 0 {
			text = text[:len(text)-1]
		}
	}
	// Matching is whitespace-insensitive: newlines, no-break spaces and runs
	// of spaces all count as one space.
	text = strings.Join(strings.Fields(text), " ")
	o.Title = strings.Join(strings.Fields(o.Title), " ")
	textScale := 1.0
	if utf8.RuneCountInString(text) > longText {
		textScale = 0.5
	}
	groups := map[[2]string]*group{}
	get := func(k WallKind, vendor string) *group {
		key := [2]string{string(k), vendor}
		g, ok := groups[key]
		if !ok {
			g = &group{kind: k, vendor: vendor, product: 1}
			groups[key] = g
		}
		return g
	}
	for _, s := range Signatures {
		if len(s.Status) > 0 && !slices.Contains(s.Status, o.Status) {
			continue
		}
		ev, ok := matchSignature(s, o, text)
		if !ok {
			continue
		}
		w := s.Weight
		if s.Field == FieldText || s.Widget {
			w *= textScale
		}
		get(s.Kind, s.Vendor).add(s, w, ev)
	}
	addLoginEvidence(o, text, textScale, get)

	// Vendor-neutral evidence also counts for each vendor group of its kind.
	for key, g := range groups {
		if key[1] == "" {
			continue
		}
		if gen, ok := groups[[2]string{key[0], ""}]; ok {
			g.product *= gen.product
			g.textMax = math.Max(g.textMax, gen.textMax)
			g.evidence = append(g.evidence, gen.evidence...)
			g.ids = append(g.ids, gen.ids...)
			g.grace = max(g.grace, gen.grace)
		}
	}
	var best *group
	bestScore := 0.0
	for _, g := range groups {
		s := g.score()
		if best == nil || s > bestScore+1e-9 ||
			(math.Abs(s-bestScore) < 1e-9 && (kindPriority[g.kind] > kindPriority[best.kind] ||
				(g.kind == best.kind && g.vendor > best.vendor))) {
			best, bestScore = g, s
		}
	}
	if best == nil || bestScore < Threshold {
		v := Verdict{Kind: WallNone, Next: NextContinue}
		if best != nil {
			v.Confidence = round2(bestScore)
		}
		return v
	}
	v := Verdict{Kind: best.kind, Vendor: best.vendor, Confidence: round2(bestScore),
		Evidence: dedupe(best.evidence), Signatures: dedupe(best.ids), Grace: best.grace}
	switch v.Kind {
	case WallChallenge:
		v.Next = NextHandoff
		if v.Grace > 0 {
			v.Next = NextRecheck
		}
	case WallCaptcha:
		v.Next = NextHandoff
		if v.Grace > 0 {
			v.Next = NextRecheck
		}
	case WallLogin:
		v.Next = NextLogin
	case WallBlock:
		v.Next = NextStop
	case WallRateLimited:
		v.Next = NextBackoff
		now := o.Now
		if now.IsZero() {
			now = time.Now()
		}
		if d, ok := ParseRetryAfter(o.Header.Get("Retry-After"), now); ok {
			v.RetryAfter = min(d, MaxRetryAfter)
		}
	}
	return v
}

func matchSignature(s Signature, o Observation, text string) (string, bool) {
	one := func(val string) bool {
		if s.Match != nil && !s.Match.MatchString(val) {
			return false
		}
		return s.Exclude == nil || !s.Exclude.MatchString(val)
	}
	switch s.Field {
	case FieldStatus:
		if o.Status != 0 && (len(s.Status) > 0 || one(fmt.Sprint(o.Status))) {
			return fmt.Sprintf("HTTP %d", o.Status), true
		}
	case FieldURL:
		if o.URL != "" && one(o.URL) {
			return "url " + o.quote(stripQuery(o.URL), 100), true
		}
	case FieldHeader:
		vals := o.Header.Values(s.Header)
		for _, v := range vals {
			if one(v) {
				return fmt.Sprintf("header %s: %s", strings.ToLower(s.Header), o.quote(v, 60)), true
			}
		}
	case FieldTitle:
		t := strings.TrimSpace(o.Title)
		if t != "" && one(t) {
			return fmt.Sprintf("title %q", o.quote(t, 80)), true
		}
	case FieldText:
		if text == "" || s.Match == nil {
			return "", false
		}
		if loc := s.Match.FindStringIndex(text); loc != nil {
			return fmt.Sprintf("text %q", o.quote(text[loc[0]:loc[1]], 80)), true
		}
	case FieldFrame, FieldScript:
		list := o.FrameURLs
		if s.Field == FieldScript {
			list = o.ScriptURLs
		}
		for _, u := range list {
			if one(u) {
				return string(s.Field) + " " + o.quote(stripQuery(u), 100), true
			}
		}
	}
	return "", false
}

// addLoginEvidence applies the login-wall rules. They need the requested
// page, so they are code rather than table rows: a sign-in page counts as a
// wall only when the agent asked for a different page.
func addLoginEvidence(o Observation, text string, textScale float64, get func(WallKind, string) *group) {
	if o.RequestedURL == "" {
		return
	}
	req, err1 := url.Parse(o.RequestedURL)
	fin, err2 := url.Parse(o.URL)
	if err1 != nil || err2 != nil || fin.Host == "" {
		return
	}
	if isLoginURL(req) {
		return // the agent asked for a sign-in page and got one
	}
	g := func() *group { return get(WallLogin, "") }
	moved := !samePage(req, fin)
	if moved && isLoginURL(fin) {
		g().add(Signature{ID: "login-redirect", Field: FieldURL}, 0.6, "redirected to sign-in page "+o.quote(stripQuery(o.URL), 100))
	}
	if o.PasswordField {
		// On the page that was asked for, a password box on a long, readable
		// page is a sidebar login, not a wall.
		w := 0.45
		if !moved {
			w *= textScale
		}
		g().add(Signature{ID: "login-password-field", Field: FieldFrame}, w, "password field on a page that was not asked for as a sign-in page")
	}
	if loc := loginTextRE.FindStringIndex(text); loc != nil {
		g().add(Signature{ID: "login-text", Field: FieldText}, 0.4*textScale, fmt.Sprintf("text %q", o.quote(text[loc[0]:loc[1]], 80)))
	}
}

func isLoginURL(u *url.URL) bool {
	return loginHostRE.MatchString(u.Hostname()) || loginPathRE.MatchString(u.EscapedPath())
}

func samePage(a, b *url.URL) bool {
	ha := strings.TrimPrefix(strings.ToLower(a.Hostname()), "www.")
	hb := strings.TrimPrefix(strings.ToLower(b.Hostname()), "www.")
	pa := strings.TrimSuffix(a.EscapedPath(), "/")
	pb := strings.TrimSuffix(b.EscapedPath(), "/")
	return ha == hb && pa == pb
}

// Notice returns the notice telling the agent about a wall, or nil. The text
// says what happened and what not to do; data carries the details.
func (v Verdict) Notice(pageURL string) *action.Notice {
	if !v.Wall() {
		return nil
	}
	host := pageURL
	if u, err := url.Parse(pageURL); err == nil && u.Host != "" {
		host = u.Hostname()
	}
	who := ""
	if v.Vendor != "" {
		who = vendorNames[v.Vendor] + " "
		if vendorNames[v.Vendor] == "" {
			who = v.Vendor + " "
		}
	}
	var text, typ = "", NoticeBotWall
	switch v.Kind {
	case WallChallenge:
		text = fmt.Sprintf("%sbot check on %s. Do not retry or click through it; a person takes over if it does not clear.", who, host)
	case WallCaptcha:
		text = fmt.Sprintf("%sCAPTCHA on %s. Do not try to solve it; a person is asked to.", who, host)
	case WallBlock:
		text = fmt.Sprintf("%s has blocked this browser (%sblock page). Stop sending requests to it and tell the user.", host, who)
	case WallRateLimited:
		text = fmt.Sprintf("%s asks for fewer requests (%srate limit). Requests to it are paused", host, who)
		if v.RetryAfter > 0 {
			text += " for " + roundDur(v.RetryAfter).String()
		}
		text += "."
	case WallLogin:
		typ = NoticeLoginWall
		text = fmt.Sprintf("%s wants a signed-in user. Ask the user to sign in; do not guess credentials.", host)
	}
	data := map[string]any{"kind": string(v.Kind), "url": stripQuery(pageURL), "confidence": v.Confidence,
		"evidence": v.Evidence, "next": string(v.Next)}
	if v.Vendor != "" {
		data["vendor"] = v.Vendor
	}
	if v.Grace > 0 {
		data["grace_ms"] = v.Grace.Milliseconds()
	}
	if v.RetryAfter > 0 {
		data["retry_after_ms"] = v.RetryAfter.Milliseconds()
	}
	return &action.Notice{Type: typ, Text: strings.TrimSpace(strings.ToUpper(text[:1]) + text[1:]), Data: data}
}

var vendorNames = map[string]string{
	"cloudflare": "Cloudflare", "turnstile": "Cloudflare Turnstile", "recaptcha": "reCAPTCHA", "hcaptcha": "hCaptcha",
	"google_sorry": "Google", "datadome": "DataDome", "perimeterx": "HUMAN (PerimeterX)", "imperva": "Imperva",
	"akamai": "Akamai", "aws_waf": "AWS WAF",
}

// stripQuery returns s without credentials (userinfo), query and fragment,
// for evidence and notices.
func stripQuery(s string) string {
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	if u, err := url.Parse(s); err == nil && u.User != nil {
		u.User = nil
		return u.String()
	}
	// Unparsable: drop anything up to an '@' in the authority by hand.
	if i := strings.Index(s, "://"); i >= 0 {
		rest := s[i+3:]
		end := strings.IndexByte(rest, '/')
		if end < 0 {
			end = len(rest)
		}
		if at := strings.LastIndexByte(rest[:end], '@'); at >= 0 {
			return s[:i+3] + rest[at+1:]
		}
	}
	return s
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func round2(f float64) float64 { return math.Round(f*100) / 100 }
