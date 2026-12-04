package pace

import (
	"regexp"
	"time"
)

// Field is the part of an Observation a signature looks at.
type Field string

// Fields.
const (
	FieldURL    Field = "url"    // the final main-frame URL
	FieldStatus Field = "status" // the main document's HTTP status
	FieldHeader Field = "header" // one response header (Header names it)
	FieldTitle  Field = "title"  // the document title
	FieldText   Field = "text"   // the visible-text sample
	FieldFrame  Field = "frame"  // an iframe's URL
	FieldScript Field = "script" // a script's URL
)

// Signature is one piece of public evidence that a page is a wall.
//
// Signatures of one kind and vendor add up: confidence is
// 1 - prod(1 - Weight) over the signatures that matched, except that text
// signatures in a group count once (the strongest), so an article quoting
// several challenge phrases does not add up to a challenge. Vendor-neutral
// signatures (Vendor "") also add to every vendor group of the same kind. A
// verdict needs Threshold.
type Signature struct {
	// ID is a stable name for logs and tests.
	ID string
	// Vendor is the vendor family ("" for vendor-neutral evidence).
	Vendor string
	Kind   WallKind
	Field  Field
	// Header is the header name for FieldHeader.
	Header string
	// Match must match the field. nil means "present" (headers) or "any".
	Match *regexp.Regexp
	// Exclude, when it matches the same value, cancels the match.
	Exclude *regexp.Regexp
	// Widget marks an embeddable widget (a CAPTCHA checkbox) rather than a
	// full-page challenge. Like text, its weight is halved on long pages: a
	// widget in a comment form under an article does not make the article a
	// wall, while a short page that is little more than the widget is one.
	Widget bool
	// Status, when set, limits the signature to these HTTP statuses.
	Status []int
	Weight float64
	// Grace is how long a challenge of this kind often takes to clear on its
	// own; the caller re-checks after it before handing off.
	Grace time.Duration
	// Basis says why this is public knowledge, for whoever updates the table.
	Basis string
}

// Threshold is the confidence a verdict needs.
const Threshold = 0.5

func re(s string) *regexp.Regexp { return regexp.MustCompile(s) }

// Signatures is the recognition table. Every entry rests on what a vendor
// documents or what any visitor sees on the vendor's public pages (host
// names, header names, page titles, visible wording); no vendor code is
// copied. Keep entries narrow: a false wall stops an agent for nothing.
var Signatures = []Signature{
	// --- Vendor-neutral HTTP semantics -----------------------------------
	{ID: "http-429", Kind: WallRateLimited, Field: FieldStatus, Status: []int{429}, Weight: 0.9,
		Basis: "RFC 6585 section 4: 429 Too Many Requests means the client sent too many requests."},
	{ID: "http-503-retry-after", Kind: WallRateLimited, Field: FieldHeader, Header: "Retry-After", Status: []int{503}, Weight: 0.6,
		Basis: "RFC 9110 section 10.2.3: a 503 with Retry-After asks the client to come back later."},
	{ID: "http-401", Kind: WallLogin, Field: FieldStatus, Status: []int{401}, Weight: 0.8,
		Basis: "RFC 9110 section 15.5.2: 401 means the request lacks valid authentication credentials."},
	{ID: "http-403", Kind: WallBlock, Field: FieldStatus, Status: []int{403}, Weight: 0.35,
		Basis: "RFC 9110 section 15.5.4: 403 Forbidden. Weak alone: many sites use it for ordinary permission errors."},
	{ID: "challenge-status", Kind: WallChallenge, Field: FieldStatus, Status: []int{403, 429, 503}, Weight: 0.2,
		Basis: "Interstitial challenges are served with 403, 429 or 503 so caches and crawlers do not keep them; only corroborates other evidence."},
	{ID: "text-rate-limited", Kind: WallRateLimited, Field: FieldText, Status: []int{429, 503},
		Match: re(`(?i)\b(too many requests|you are being rate[- ]limited|rate limit exceeded)\b`), Weight: 0.5,
		Basis: "Common wording of rate-limit pages; only counted with a 429 or 503."},

	// --- Vendor-neutral wording --------------------------------------------
	{ID: "text-verify-human", Kind: WallChallenge, Field: FieldText, Status: []int{403, 429, 503},
		Match: re(`(?i)\b(verify(ing)? (that )?you are (a )?human|checking (if the site connection is secure|your browser before accessing))\b`), Weight: 0.45,
		Basis: "Wording shown by interstitial human checks of several vendors, which serve them with 403, 429 or 503; only counted with those statuses (FAQ pages quote it too)."},
	{ID: "text-robot", Kind: WallCaptcha, Field: FieldText,
		Match: re(`(?i)\b(are you a robot\??|complete the (security check|captcha) (to|before) (continue|proceed|access))`), Weight: 0.45,
		Basis: "Wording shown above CAPTCHA forms on block pages."},
	{ID: "text-unusual-traffic", Kind: WallCaptcha, Field: FieldText,
		Match: re(`(?i)unusual traffic from your (computer|network|device)`), Weight: 0.45,
		Basis: "Wording of search-engine abuse pages, publicly visible."},
	{ID: "text-access-denied", Kind: WallBlock, Field: FieldText, Status: []int{403},
		Match: re(`(?i)\b(access (to this page has been )?denied|you don'?t have permission to access|request (was )?blocked)\b`), Weight: 0.35,
		Basis: "Wording of WAF block pages; only counted with a 403."},

	// --- Google "sorry" page -----------------------------------------------
	{ID: "google-sorry-url", Vendor: "google_sorry", Kind: WallCaptcha, Field: FieldURL,
		Match: re(`^https?://(www\.|ipv4\.|ipv6\.)?google\.[a-z.]+/sorry/`), Weight: 0.95,
		Basis: "Google redirects traffic it suspects is automated to /sorry/ on its own domain, a publicly visible URL."},
	{ID: "google-sorry-text", Vendor: "google_sorry", Kind: WallCaptcha, Field: FieldText,
		Match: re(`(?i)our systems have detected unusual traffic from your computer network`), Weight: 0.6,
		Basis: "The sentence Google's /sorry/ page shows."},

	// --- Cloudflare ----------------------------------------------------------
	{ID: "cloudflare-mitigated", Vendor: "cloudflare", Kind: WallChallenge, Field: FieldHeader, Header: "Cf-Mitigated",
		Match: re(`(?i)^challenge$`), Weight: 0.95, Grace: 10 * time.Second,
		Basis: "Cloudflare documents the cf-mitigated: challenge response header on challenge pages so clients can detect them."},
	{ID: "cloudflare-challenge-script", Vendor: "cloudflare", Kind: WallChallenge, Field: FieldScript,
		Match: re(`/cdn-cgi/challenge-platform/`), Exclude: re(`/turnstile/`), Weight: 0.6, Grace: 10 * time.Second,
		Basis: "Challenge pages load their script from the documented /cdn-cgi/challenge-platform/ path."},
	{ID: "cloudflare-title", Vendor: "cloudflare", Kind: WallChallenge, Field: FieldTitle,
		Match: re(`^Just a moment\.\.\.$`), Weight: 0.4, Grace: 10 * time.Second,
		Basis: "Title of Cloudflare's interstitial challenge page. Weak alone: single-page apps use the same loading title."},
	{ID: "cloudflare-server", Vendor: "cloudflare", Kind: WallChallenge, Field: FieldHeader, Header: "Server",
		Match: re(`(?i)^cloudflare$`), Status: []int{403, 429, 503}, Weight: 0.1,
		Basis: "Every Cloudflare-proxied response says Server: cloudflare; only ties other evidence to the vendor, and only on the statuses challenges use."},
	{ID: "cloudflare-enable-js", Vendor: "cloudflare", Kind: WallChallenge, Field: FieldText,
		Match: re(`(?i)enable javascript and cookies to continue`), Weight: 0.35,
		Basis: "The no-script text of Cloudflare's challenge page."},
	{ID: "cloudflare-block-title", Vendor: "cloudflare", Kind: WallBlock, Field: FieldTitle,
		Match: re(`^Attention Required! \| Cloudflare$`), Weight: 0.9,
		Basis: "Title of Cloudflare's firewall block page (error 1020 and similar)."},
	{ID: "cloudflare-block-text", Vendor: "cloudflare", Kind: WallBlock, Field: FieldText,
		Match: re(`(?i)sorry, you have been blocked`), Weight: 0.6,
		Basis: "Heading of Cloudflare's firewall block page."},
	{ID: "cloudflare-1015", Vendor: "cloudflare", Kind: WallRateLimited, Field: FieldText, Status: []int{429, 503},
		Match: re(`(?i)error\s*1015\b|you are being rate limited`), Weight: 0.6,
		Basis: "Cloudflare documents error 1015 as its rate-limiting page; only counted with a 429 or 503."},

	// --- Cloudflare Turnstile ------------------------------------------------
	{ID: "turnstile-frame", Vendor: "turnstile", Kind: WallCaptcha, Field: FieldFrame,
		Match: re(`^https://challenges\.cloudflare\.com/cdn-cgi/challenge-platform/.*turnstile`), Weight: 0.85, Grace: 8 * time.Second, Widget: true,
		Basis: "Turnstile widgets are iframes from challenges.cloudflare.com, as Cloudflare's integration docs show; managed mode often passes on its own."},
	{ID: "turnstile-script", Vendor: "turnstile", Kind: WallCaptcha, Field: FieldScript,
		Match: re(`^https://challenges\.cloudflare\.com/turnstile/v0/api\.js`), Weight: 0.15,
		Basis: "The documented Turnstile loader. Loading it does not mean a widget is shown."},

	// --- Google reCAPTCHA ----------------------------------------------------
	{ID: "recaptcha-bframe", Vendor: "recaptcha", Kind: WallCaptcha, Field: FieldFrame,
		Match: re(`^https://(www\.)?(google\.com|recaptcha\.net)/recaptcha/(api2|enterprise)/bframe`), Weight: 0.9,
		Basis: "The image-challenge popup of reCAPTCHA v2 is an iframe at /recaptcha/api2/bframe (or enterprise), visible in any page's frame list."},
	{ID: "recaptcha-anchor", Vendor: "recaptcha", Kind: WallCaptcha, Field: FieldFrame,
		Match: re(`^https://(www\.)?(google\.com|recaptcha\.net)/recaptcha/(api2|enterprise)/anchor`), Exclude: re(`[?&]size=invisible\b`), Weight: 0.6, Widget: true,
		Basis: "The 'I'm not a robot' checkbox is an iframe at /recaptcha/api2/anchor; invisible (v3-style) widgets say size=invisible and are not walls."},
	{ID: "recaptcha-script", Vendor: "recaptcha", Kind: WallCaptcha, Field: FieldScript,
		Match: re(`/recaptcha/(api|enterprise)\.js`), Weight: 0.1,
		Basis: "The documented loader; many sites load it for invisible scoring only."},

	// --- hCaptcha ---------------------------------------------------------------
	{ID: "hcaptcha-challenge", Vendor: "hcaptcha", Kind: WallCaptcha, Field: FieldFrame,
		Match: re(`^https://([a-z0-9-]+\.)?hcaptcha\.com/captcha/.*#frame=challenge`), Weight: 0.9,
		Basis: "hCaptcha's challenge is an iframe from *.hcaptcha.com with #frame=challenge, visible in the frame list."},
	{ID: "hcaptcha-checkbox", Vendor: "hcaptcha", Kind: WallCaptcha, Field: FieldFrame,
		Match: re(`^https://([a-z0-9-]+\.)?hcaptcha\.com/captcha/.*#frame=checkbox`), Exclude: re(`size=invisible`), Weight: 0.6, Widget: true,
		Basis: "hCaptcha's checkbox widget iframe (#frame=checkbox)."},
	{ID: "hcaptcha-script", Vendor: "hcaptcha", Kind: WallCaptcha, Field: FieldScript,
		Match: re(`^https://js\.hcaptcha\.com/1/api\.js`), Weight: 0.1,
		Basis: "The documented loader."},

	// --- DataDome --------------------------------------------------------------
	{ID: "datadome-frame", Vendor: "datadome", Kind: WallCaptcha, Field: FieldFrame,
		Match: re(`^https://geo\.captcha-delivery\.com/(captcha|interstitial)/`), Weight: 0.9,
		Basis: "DataDome serves its challenge in an iframe from geo.captcha-delivery.com, a host visible on its block pages."},
	{ID: "datadome-script", Vendor: "datadome", Kind: WallCaptcha, Field: FieldScript,
		Match: re(`^https://ct\.captcha-delivery\.com/`), Weight: 0.5,
		Basis: "The challenge page's script host."},
	{ID: "datadome-header-403", Vendor: "datadome", Kind: WallCaptcha, Field: FieldHeader, Header: "X-Datadome", Status: []int{403}, Weight: 0.55,
		Basis: "DataDome-protected sites answer with an X-DataDome header; with a 403 it marks DataDome's block/challenge response."},

	// --- HUMAN (PerimeterX) -----------------------------------------------------
	{ID: "perimeterx-title", Vendor: "perimeterx", Kind: WallCaptcha, Field: FieldTitle,
		Match: re(`^Access to this page has been denied\.?$`), Weight: 0.55,
		Basis: "Title of the HUMAN (PerimeterX) block page."},
	{ID: "perimeterx-press-hold", Vendor: "perimeterx", Kind: WallCaptcha, Field: FieldText,
		Match: re(`(?i)press (&|and) hold`), Weight: 0.45,
		Basis: "The 'Press & Hold' instruction of the HUMAN challenge."},
	{ID: "perimeterx-script", Vendor: "perimeterx", Kind: WallCaptcha, Field: FieldScript,
		Match: re(`^https://(captcha\.px-cdn\.net|captcha\.px-cloud\.net|client\.px-cloud\.net)/`), Status: []int{403}, Weight: 0.5,
		Basis: "Script hosts of the HUMAN challenge as seen on its block page; only counted with a 403."},

	// --- Imperva (Incapsula) -----------------------------------------------------
	{ID: "imperva-resource", Vendor: "imperva", Kind: WallChallenge, Field: FieldFrame,
		Match: re(`/_Incapsula_Resource\b`), Weight: 0.75,
		Basis: "Imperva's challenge and block pages embed an iframe at /_Incapsula_Resource on the protected site."},
	{ID: "imperva-incident", Vendor: "imperva", Kind: WallBlock, Field: FieldText,
		Match: re(`(?i)request unsuccessful\. incapsula incident id`), Weight: 0.9,
		Basis: "The sentence Imperva's block page shows."},
	{ID: "imperva-header", Vendor: "imperva", Kind: WallBlock, Field: FieldHeader, Header: "X-Cdn",
		Match: re(`(?i)imperva|incapsula`), Weight: 0.15,
		Basis: "Imperva-proxied responses carry X-CDN: Imperva; only ties other evidence to the vendor."},

	// --- Akamai --------------------------------------------------------------------
	{ID: "akamai-reference", Vendor: "akamai", Kind: WallBlock, Field: FieldText, Status: []int{403},
		Match: re(`(?i)reference\s*#\s*\d{1,3}\.[0-9a-f]{6,10}\.\d{9,10}\.[0-9a-f]{6,10}\b`), Weight: 0.6,
		Basis: "Akamai's 'Access Denied' page (a 403) ends with 'Reference #<edge id>.<hex id>.<unix time>.<hex id>'; the field shapes keep section numbers like 4.2.1.3 out."},
	{ID: "akamai-server", Vendor: "akamai", Kind: WallBlock, Field: FieldHeader, Header: "Server",
		Match: re(`(?i)^AkamaiGHost$`), Status: []int{403}, Weight: 0.3,
		Basis: "Akamai edge errors say Server: AkamaiGHost; only counted with a 403."},

	// --- AWS WAF ---------------------------------------------------------------------
	{ID: "awswaf-captcha", Vendor: "aws_waf", Kind: WallCaptcha, Field: FieldHeader, Header: "X-Amzn-Waf-Action",
		Match: re(`(?i)^captcha$`), Weight: 0.95,
		Basis: "AWS WAF documents the x-amzn-waf-action: captcha header on its CAPTCHA responses."},
	{ID: "awswaf-challenge", Vendor: "aws_waf", Kind: WallChallenge, Field: FieldHeader, Header: "X-Amzn-Waf-Action",
		Match: re(`(?i)^challenge$`), Weight: 0.95, Grace: 5 * time.Second,
		Basis: "AWS WAF documents the x-amzn-waf-action: challenge header on its silent-challenge responses."},
}

// loginPathRE matches URLs of sign-in pages.
var loginPathRE = re(`(?i)(^|/)(log-?in|sign-?in|sign_in|signon|auth|authenticate|authorize|sso|session|sessions/new|users/sign_in|wp-login\.php|accounts?/login|oauth2?/authorize)(/|$|\.|\?)`)

// loginHostRE matches hosts dedicated to signing in.
var loginHostRE = re(`(?i)^(login|signin|accounts?|auth|sso|id|idp)\.`)

// loginTextRE matches wording that asks the visitor to sign in to go on.
var loginTextRE = re(`(?i)\b(sign|log) ?in to (continue|view|see|read|access)\b|\byou (must|need to) (be )?(signed|logged) in\b|\bplease (sign|log) ?in\b`)
