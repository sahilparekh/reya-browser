package markdown

import (
	"regexp"
	"strings"

	"golang.org/x/net/html"
)

// Main-content extraction, after the scoring idea of Mozilla's Readability:
// boilerplate is set aside by tag, role and class/id hints; an article or
// main element wins when there is exactly one; otherwise paragraphs score
// their ancestors (more text and commas score higher, link-heavy blocks
// lower) and the best container is taken with its good siblings. Nothing in
// the tree is changed: the result is a list of roots and a set of nodes to
// skip.

var (
	reUnlikely = regexp.MustCompile(`(?i)-ad-|ai2html|banner|breadcrumb|combx|comment|community|cover-wrap|disqus|extra|footer|gdpr|header|legends|menu|related|remark|replies|rss|shoutbox|sidebar|skyscraper|social|sponsor|supplemental|ad-break|agegate|pagination|pager|popup|yom-remote|cookie|consent|newsletter|subscribe|share|sharing|promo|advert|outbrain|taboola|signup|toolbar|skip-link|skiplink`)
	reMaybe    = regexp.MustCompile(`(?i)and|article|body|column|content|main|mathjax|shadow`)
	rePositive = regexp.MustCompile(`(?i)article|body|content|entry|hentry|h-entry|main|page|pagination|post|text|blog|story|prose|markdown|documentation`)
	reNegative = regexp.MustCompile(`(?i)-ad-|hidden|^hid$| hid$| hid |^hid |banner|combx|comment|com-|contact|footer|gdpr|masthead|media|meta|outbrain|promo|related|scroll|share|shoutbox|sidebar|skyscraper|sponsor|shopping|tags|widget|cookie|consent|newsletter|nav|menu|breadcrumb`)
)

// boilerRoles are ARIA landmarks that are never the main content.
var boilerRoles = map[string]bool{
	"navigation": true, "banner": true, "contentinfo": true, "complementary": true, "dialog": true,
	"alertdialog": true, "menu": true, "menubar": true, "search": true, "toolbar": true, "tablist": true,
	"tooltip": true,
}

// readable picks the main content. It returns nil roots when nothing
// stands out.
func readable(d *docInfo) ([]*html.Node, map[*html.Node]bool) {
	body := d.body
	total := d.textLen[body]
	if total == 0 {
		return nil, nil
	}
	drop := map[*html.Node]bool{}

	// Boilerplate by tag, role and class/id.
	preorder(body, func(n *html.Node) bool {
		if n == body || n.Type != html.ElementNode {
			return n.Type == html.ElementNode || n.Type == html.DocumentNode
		}
		switch n.Data {
		case "article", "main", "pre", "code", "table", "a", "html", "body":
			return true
		}
		if d.textLen[n]*2 > total { // never set aside most of the page
			return true
		}
		if unlikely(n) {
			drop[n] = true
			return false
		}
		return true
	})

	// An explicit main content element.
	if root := explicitMain(d, drop); root != nil {
		cleanInside(d, []*html.Node{root}, drop)
		return []*html.Node{root}, drop
	}

	// Score paragraphs into their ancestors.
	scores := map[*html.Node]float64{}
	var order []*html.Node
	seed := func(n *html.Node) {
		if _, ok := scores[n]; ok {
			return
		}
		scores[n] = tagScore(n) + classWeight(n)
		order = append(order, n)
	}
	preorder(body, func(n *html.Node) bool {
		if drop[n] {
			return false
		}
		if n.Type != html.ElementNode {
			return n.Type == html.DocumentNode
		}
		if !paragraphLike(d, n) {
			return true
		}
		l := d.textLen[n]
		if l < 25 {
			return false
		}
		text := textOf(n)
		score := 1 + float64(strings.Count(text, ",")+strings.Count(text, "，")+strings.Count(text, "、")) + min(float64(l)/100, 3)
		level := 0
		for a := n.Parent; a != nil && level < 5; a = a.Parent {
			if a.Type != html.ElementNode {
				break
			}
			seed(a)
			div := 1.0
			switch {
			case level == 1:
				div = 2
			case level > 1:
				div = float64(level) * 3
			}
			scores[a] += score / div
			if a == body {
				break
			}
			level++
		}
		return n.Data != "p" && n.Data != "pre"
	})
	var top *html.Node
	best := 0.0
	final := map[*html.Node]float64{}
	for _, n := range order {
		s := scores[n] * (1 - linkDensity(d, n))
		final[n] = s
		if top == nil || s > best {
			top, best = n, s
		}
	}
	if top == nil {
		return nil, nil
	}
	// A candidate holding most of the page's prose can still be a wrapper
	// around one good child: prefer the child when it carries nearly all
	// the parent's text.
	for {
		var only *html.Node
		count := 0
		for c := top.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && !drop[c] && d.textLen[c] > 0 {
				count++
				only = c
			}
		}
		if count != 1 || d.textLen[only]*10 < d.textLen[top]*9 {
			break
		}
		top = only
	}
	if top == body {
		cleanInside(d, []*html.Node{body}, drop)
		return []*html.Node{body}, drop
	}

	// Siblings that belong to the article.
	roots := []*html.Node{top}
	if parent := top.Parent; parent != nil && parent != body.Parent {
		roots = roots[:0]
		threshold := max(10, best*0.2)
		for s := parent.FirstChild; s != nil; s = s.NextSibling {
			if drop[s] {
				continue
			}
			if s == top {
				roots = append(roots, s)
				continue
			}
			if s.Type != html.ElementNode {
				continue
			}
			if v, ok := final[s]; ok && v >= threshold {
				roots = append(roots, s)
				continue
			}
			if paragraphLike(d, s) || isTag(s, "ul") || isTag(s, "ol") || isTag(s, "pre") || isTag(s, "table") || isTag(s, "figure") {
				l, ld := d.textLen[s], linkDensity(d, s)
				if l > 80 && ld < 0.25 || l > 0 && ld == 0 && strings.Contains(textOf(s), ". ") {
					roots = append(roots, s)
				}
			}
			if isHeading(s) && d.textLen[s] > 0 && nextIsRoot(s, top) {
				roots = append(roots, s)
			}
		}
	}
	cleanInside(d, roots, drop)
	return roots, drop
}

// nextIsRoot reports whether h directly precedes top (a heading placed just
// before the article body).
func nextIsRoot(h, top *html.Node) bool {
	for s := h.NextSibling; s != nil; s = s.NextSibling {
		if s == top {
			return true
		}
		if s.Type == html.ElementNode {
			return false
		}
	}
	return false
}

func isHeading(n *html.Node) bool {
	if n.Type != html.ElementNode || len(n.Data) != 2 || n.Data[0] != 'h' {
		return false
	}
	return n.Data[1] >= '1' && n.Data[1] <= '6'
}

// explicitMain returns the single article or main element, if any.
func explicitMain(d *docInfo, drop map[*html.Node]bool) *html.Node {
	var articles, mains []*html.Node
	preorder(d.body, func(n *html.Node) bool {
		if drop[n] {
			return false
		}
		if n.Type != html.ElementNode {
			return n.Type == html.DocumentNode
		}
		if n.Data == "article" {
			articles = append(articles, n)
			return false // nested articles are comments or cards
		}
		if n.Data == "main" || strings.EqualFold(attrOf(n, "role"), "main") {
			mains = append(mains, n)
		}
		return true
	})
	pick := func(list []*html.Node) *html.Node {
		var best, second *html.Node
		for _, n := range list {
			switch {
			case best == nil || d.textLen[n] > d.textLen[best]:
				best, second = n, best
			case second == nil || d.textLen[n] > d.textLen[second]:
				second = n
			}
		}
		if best == nil || d.textLen[best] < 200 {
			return nil
		}
		if second != nil && d.textLen[best] < 3*d.textLen[second] {
			return nil // a listing of several articles
		}
		return best
	}
	if a := pick(articles); a != nil {
		return a
	}
	if len(mains) > 0 {
		// The innermost main that holds most of the outer one's text.
		m := pick(mains[:1])
		for _, x := range mains[1:] {
			if m != nil && isAncestor(m, x) && d.textLen[x]*10 >= d.textLen[m]*8 {
				m = x
			}
		}
		return m
	}
	return nil
}

func isAncestor(a, n *html.Node) bool {
	for p := n.Parent; p != nil; p = p.Parent {
		if p == a {
			return true
		}
	}
	return false
}

// cleanInside sets aside link-heavy blocks (related links, share bars, tag
// lists) inside the chosen content.
func cleanInside(d *docInfo, roots []*html.Node, drop map[*html.Node]bool) {
	total := 0
	for _, r := range roots {
		total += d.textLen[r]
	}
	for _, r := range roots {
		preorder(r, func(n *html.Node) bool {
			if drop[n] {
				return false
			}
			if n.Type != html.ElementNode || n == r {
				return n.Type == html.ElementNode || n.Type == html.DocumentNode
			}
			switch n.Data {
			case "div", "section", "ul", "ol", "nav", "aside", "footer", "header", "form", "menu":
			default:
				return true
			}
			l := d.textLen[n]
			if l == 0 || l*4 >= total {
				return true
			}
			if linkDensity(d, n) > 0.5 || classWeight(n) < 0 && linkDensity(d, n) > 0.2 {
				if !containsAny(n, "pre", "table") {
					drop[n] = true
					return false
				}
			}
			return true
		})
	}
}

func containsAny(n *html.Node, tags ...string) bool {
	found := false
	preorder(n, func(c *html.Node) bool {
		if found {
			return false
		}
		if c != n && c.Type == html.ElementNode {
			for _, t := range tags {
				if c.Data == t {
					found = true
				}
			}
		}
		return !found
	})
	return found
}

// unlikely reports boilerplate.
func unlikely(n *html.Node) bool {
	switch n.Data {
	case "nav", "aside", "footer", "menu", "dialog", "search":
		return true
	case "header":
		for p := n.Parent; p != nil; p = p.Parent {
			if isTag(p, "article") || isTag(p, "main") {
				return false
			}
		}
		return true
	}
	if boilerRoles[strings.ToLower(strings.TrimSpace(attrOf(n, "role")))] {
		return true
	}
	cls := attrOf(n, "class") + " " + attrOf(n, "id")
	if strings.TrimSpace(cls) == "" {
		return false
	}
	if adToken(cls) {
		return true
	}
	return reUnlikely.MatchString(cls) && !reMaybe.MatchString(cls)
}

// adToken reports a class or id word that names an advertisement slot:
// ad, ads, ad-*, ads-*, *-ad, *-ads, adsbygoogle, sponsored.
func adToken(cls string) bool {
	for _, t := range strings.Fields(strings.ToLower(cls)) {
		switch {
		case t == "ad" || t == "ads" || t == "adsbygoogle" || t == "sponsored" || t == "advertisement":
			return true
		case strings.HasPrefix(t, "ad-") || strings.HasPrefix(t, "ads-") || strings.HasPrefix(t, "ad_"):
			return true
		case strings.HasSuffix(t, "-ad") || strings.HasSuffix(t, "-ads") || strings.HasSuffix(t, "_ad"):
			return true
		}
	}
	return false
}

func tagScore(n *html.Node) float64 {
	switch n.Data {
	case "div", "article", "main":
		return 5
	case "pre", "td", "blockquote", "section":
		return 3
	case "address", "ol", "ul", "dl", "dd", "dt", "li", "form":
		return -3
	case "h1", "h2", "h3", "h4", "h5", "h6", "th":
		return -5
	}
	return 0
}

func classWeight(n *html.Node) float64 {
	w := 0.0
	for _, v := range []string{attrOf(n, "class"), attrOf(n, "id")} {
		if v == "" {
			continue
		}
		if reNegative.MatchString(v) {
			w -= 25
		}
		if rePositive.MatchString(v) {
			w += 25
		}
	}
	return w
}

func linkDensity(d *docInfo, n *html.Node) float64 {
	t := d.textLen[n]
	if t == 0 {
		return 0
	}
	return float64(d.linkLen[n]) / float64(t)
}

// paragraphLike reports text containers that score their ancestors: p, pre,
// td, blockquote, and divs or sections without block children.
func paragraphLike(d *docInfo, n *html.Node) bool {
	switch n.Data {
	case "p", "pre", "td", "blockquote":
		return true
	case "div", "section":
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && (blockTags[c.Data] || d.block[c]) {
				return false
			}
		}
		return true
	}
	return false
}
