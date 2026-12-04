package pace

import (
	"bufio"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"
)

// fixture is one sample page from testdata/walls.
type fixture struct {
	name       string
	obs        Observation
	wantKind   WallKind
	wantVendor string
	retryAfter time.Duration
}

// loadFixture reads "Key: value" lines, a "---" line, then the HTML body.
func loadFixture(t *testing.T, path string) fixture {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	head, body, ok := strings.Cut(string(b), "\n---\n")
	if !ok {
		t.Fatalf("%s: no --- separator", path)
	}
	f := fixture{name: filepath.Base(path), obs: Observation{Header: http.Header{},
		Now: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}}
	sc := bufio.NewScanner(strings.NewReader(head))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ": ")
		if !ok {
			continue
		}
		switch k {
		case "URL":
			f.obs.URL = v
		case "Requested":
			f.obs.RequestedURL = v
		case "Status":
			f.obs.Status, _ = strconv.Atoi(v)
		case "Header":
			hk, hv, _ := strings.Cut(v, ": ")
			f.obs.Header.Add(hk, hv)
		case "Password":
			f.obs.PasswordField = v == "true"
		case "Expect":
			kind, vendor, _ := strings.Cut(v, " ")
			f.wantKind, f.wantVendor = WallKind(kind), vendor
		case "RetryAfter":
			f.retryAfter, err = time.ParseDuration(v)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	readHTML(t, body, &f.obs)
	return f
}

// readHTML fills title, visible text, iframe and script URLs and the
// password-field flag the way a snapshot would, resolving relative URLs
// against the page URL.
func readHTML(t *testing.T, body string, o *Observation) {
	t.Helper()
	doc, err := html.Parse(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	abs := func(ref string) string {
		if strings.HasPrefix(ref, "http") {
			return ref
		}
		u, _ := http.NewRequest("GET", o.URL, nil)
		r, err := u.URL.Parse(ref)
		if err != nil {
			return ref
		}
		return r.String()
	}
	var text strings.Builder
	var walk func(*html.Node, bool)
	walk = func(n *html.Node, hidden bool) {
		if n.Type == html.ElementNode {
			attr := map[string]string{}
			for _, a := range n.Attr {
				attr[a.Key] = a.Val
			}
			switch n.Data {
			case "title":
				if n.FirstChild != nil {
					o.Title = n.FirstChild.Data
				}
				return
			case "script":
				if attr["src"] != "" {
					o.ScriptURLs = append(o.ScriptURLs, abs(attr["src"]))
				}
				return
			case "iframe":
				if attr["src"] != "" {
					o.FrameURLs = append(o.FrameURLs, abs(attr["src"]))
				}
				return
			case "style", "head":
				hidden = n.Data == "style"
			case "input":
				if attr["type"] == "password" {
					o.PasswordField = true
				}
			}
		}
		if n.Type == html.TextNode && !hidden {
			text.WriteString(n.Data)
			text.WriteString(" ")
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, hidden)
		}
	}
	walk(doc, false)
	o.Text = strings.Join(strings.Fields(text.String()), " ")
}

func TestClassifyFixtures(t *testing.T) {
	files, err := filepath.Glob("testdata/walls/*.txt")
	if err != nil || len(files) < 30 {
		t.Fatalf("fixtures: %d %v", len(files), err)
	}
	walls, normals := 0, 0
	for _, path := range files {
		f := loadFixture(t, path)
		t.Run(f.name, func(t *testing.T) {
			v := Classify(f.obs)
			if v.Kind != f.wantKind || v.Vendor != f.wantVendor {
				t.Fatalf("got %s/%q (%.2f, %v), want %s/%q", v.Kind, v.Vendor, v.Confidence, v.Evidence, f.wantKind, f.wantVendor)
			}
			if f.wantKind == WallNone {
				if v.Next != NextContinue || v.Notice(f.obs.URL) != nil || v.Confidence >= Threshold {
					t.Errorf("negative has %+v", v)
				}
				return
			}
			if v.Confidence < Threshold || v.Confidence > 1 || len(v.Evidence) == 0 || len(v.Signatures) == 0 {
				t.Errorf("verdict %+v", v)
			}
			if f.retryAfter > 0 && v.RetryAfter != f.retryAfter {
				t.Errorf("retry after %s, want %s", v.RetryAfter, f.retryAfter)
			}
			n := v.Notice(f.obs.URL)
			if n == nil || n.Data["kind"] != string(v.Kind) || strings.Contains(n.Text, "?") {
				t.Errorf("notice %+v", n)
			}
		})
		if f.wantKind == WallNone {
			normals++
		} else {
			walls++
		}
	}
	if walls < 15 || normals < 15 {
		t.Errorf("want at least 15 walls and 15 normal pages, have %d and %d", walls, normals)
	}
}

func TestClassifyNextSteps(t *testing.T) {
	cases := map[string]Next{
		"cloudflare_challenge.txt": NextRecheck,
		"recaptcha_challenge.txt":  NextHandoff,
		"turnstile_widget.txt":     NextRecheck,
		"cloudflare_block.txt":     NextStop,
		"rate_limited_429.txt":     NextBackoff,
		"login_redirect.txt":       NextLogin,
		"neg_not_found.txt":        NextContinue,
	}
	for name, want := range cases {
		v := Classify(loadFixture(t, "testdata/walls/"+name).obs)
		if v.Next != want {
			t.Errorf("%s: next %s, want %s", name, v.Next, want)
		}
	}
	v := Classify(loadFixture(t, "testdata/walls/cloudflare_challenge.txt").obs)
	if v.Grace != 10*time.Second {
		t.Errorf("cloudflare grace %s", v.Grace)
	}
	n := v.Notice("https://shop.test/products?token=secret")
	if n.Type != NoticeBotWall || n.Data["vendor"] != "cloudflare" || n.Data["url"] != "https://shop.test/products" {
		t.Errorf("notice %+v", n)
	}
	if !strings.Contains(n.Text, "Cloudflare") || !strings.Contains(n.Text, "shop.test") {
		t.Errorf("notice text %q", n.Text)
	}
	lv := Classify(loadFixture(t, "testdata/walls/login_redirect.txt").obs)
	if ln := lv.Notice("https://app.test/login"); ln.Type != NoticeLoginWall {
		t.Errorf("login notice %+v", ln)
	}
}

// A sign-in page is a wall only when another page was asked for.
func TestLoginWallNeedsDifferentRequest(t *testing.T) {
	base := Observation{URL: "https://app.test/login?next=/x", Status: 200, PasswordField: true, Text: "Sign in"}
	for req, want := range map[string]WallKind{
		"":                                WallNone,
		"https://app.test/login":          WallNone,
		"https://www.app.test/login/":     WallNone,
		"https://app.test/x":              WallLogin,
		"https://app.test/account/orders": WallLogin,
	} {
		o := base
		o.RequestedURL = req
		if got := Classify(o).Kind; got != want {
			t.Errorf("requested %q: %s, want %s", req, got, want)
		}
	}
}

func TestClassifyTextBounded(t *testing.T) {
	// The phrase beyond MaxText is never seen.
	o := Observation{URL: "https://x.test/", Status: 403, Text: strings.Repeat("a", MaxText) + " verify you are human"}
	if v := Classify(o); v.Wall() {
		t.Errorf("read past MaxText: %+v", v)
	}
	// A multi-byte rune cut at the boundary does not break anything.
	o.Text = strings.Repeat("a", MaxText-1) + "é more"
	_ = Classify(o)
}

func TestSignatureTable(t *testing.T) {
	ids := map[string]bool{}
	kinds := map[WallKind]bool{WallChallenge: true, WallCaptcha: true, WallLogin: true, WallBlock: true, WallRateLimited: true}
	for _, s := range Signatures {
		if s.ID == "" || ids[s.ID] {
			t.Errorf("missing or duplicate id %q", s.ID)
		}
		ids[s.ID] = true
		if !kinds[s.Kind] || s.Weight <= 0 || s.Weight > 1 || len(s.Basis) < 20 {
			t.Errorf("%s: kind %q weight %v basis %q", s.ID, s.Kind, s.Weight, s.Basis)
		}
		if s.Field == FieldHeader && s.Header != http.CanonicalHeaderKey(s.Header) {
			t.Errorf("%s: header %q not canonical", s.ID, s.Header)
		}
		if s.Field == FieldText && s.Match == nil {
			t.Errorf("%s: text signature without a pattern", s.ID)
		}
	}
	// Recognition only: nothing in this package may act on a challenge.
	src, _ := filepath.Glob("*.go")
	forbidden := regexp.MustCompile(`(?i)\b(solve[rs]?|bypass|anti-?captcha|2captcha)\b`)
	for _, f := range src {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f)
		for i, line := range strings.Split(string(b), "\n") {
			if forbidden.MatchString(line) && !strings.Contains(line, "no bypass or") &&
				!strings.Contains(line, "solving logic") && !strings.Contains(line, "Do not try to solve") {
				t.Errorf("%s:%d mentions solving/bypassing: %s", f, i+1, strings.TrimSpace(line))
			}
		}
	}
}
