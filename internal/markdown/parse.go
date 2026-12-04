package markdown

import (
	"io"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// The HTML parser refuses documents nested deeper than 512 open elements.
// Such documents are parsed again with deeply nested start tags dropped
// (their text stays, attached to the nearest kept ancestor). The depth is
// tracked on the token stream, which can count lower than the tree builder
// (implied elements such as tbody), hence the margin and the second, lower
// cap. If both fail, only the text is kept.
var flattenCaps = []int{160, 40}

// parse parses src. degraded reports that a fallback was used.
func parse(src string) (*html.Node, bool) {
	doc, err := html.Parse(strings.NewReader(src))
	if err == nil {
		return doc, false
	}
	for _, c := range flattenCaps {
		if doc, err = html.Parse(strings.NewReader(flatten(src, c))); err == nil {
			return doc, true
		}
	}
	return textDoc(src), true
}

// voidTags never take children.
var voidTags = map[string]bool{
	"area": true, "base": true, "br": true, "col": true, "embed": true, "hr": true, "img": true,
	"input": true, "link": true, "meta": true, "param": true, "source": true, "track": true,
	"wbr": true, "keygen": true, "basefont": true, "bgsound": true, "frame": true, "image": true,
}

// flatten rewrites src with start tags deeper than maxDepth (and their
// matching end tags) removed.
func flatten(src string, maxDepth int) string {
	z := html.NewTokenizer(strings.NewReader(src))
	var b strings.Builder
	b.Grow(len(src))
	var stack []string
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			if z.Err() == io.EOF {
				break
			}
			break
		}
		raw := z.Raw()
		switch tt {
		case html.StartTagToken:
			raw = append([]byte(nil), raw...)
			name, hasAttr := z.TagName()
			tag := string(name)
			if voidTags[tag] {
				b.Write(raw)
				continue
			}
			if len(stack) >= maxDepth {
				// The tag is dropped. If the element is never shown
				// (script, style, hidden, …), its whole content goes too,
				// or it would surface as text of the ancestor.
				if hiddenTag(tag, attrsOf(z, hasAttr)) {
					skipElement(z, tag)
				}
				continue
			}
			stack = append(stack, tag)
			b.Write(raw)
		case html.EndTagToken:
			name, _ := z.TagName()
			tag := string(name)
			i := len(stack) - 1
			for i >= 0 && stack[i] != tag {
				i--
			}
			if i < 0 {
				continue // its start tag was dropped (or never there)
			}
			stack = stack[:i]
			b.Write(raw)
		default:
			b.Write(raw)
		}
	}
	return b.String()
}

// attrsOf reads the attributes of the current start tag.
func attrsOf(z *html.Tokenizer, more bool) []html.Attribute {
	var out []html.Attribute
	for more {
		var k, v []byte
		k, v, more = z.TagAttr()
		out = append(out, html.Attribute{Key: string(k), Val: string(v)})
	}
	return out
}

// hiddenTag reports whether an element with this tag and these attributes
// is never rendered (aria-hidden included: when a subtree is cut loose
// from the tree, its size is unknown, so it is treated as small).
func hiddenTag(tag string, attrs []html.Attribute) bool {
	n := &html.Node{Type: html.ElementNode, Data: tag, Attr: attrs}
	switch tag {
	case "svg", "textarea", "select", "title", "noembed", "noframes", "option", "optgroup":
		// Drawings, form values and option lists are not page text here.
		return true
	case "math":
		return false
	}
	return hidden(n) || strings.EqualFold(strings.TrimSpace(attrOf(n, "aria-hidden")), "true")
}

// skipElement consumes tokens up to the end tag that closes the element
// whose start tag (tag) was just read.
func skipElement(z *html.Tokenizer, tag string) {
	depth := 1
	for depth > 0 {
		switch z.Next() {
		case html.ErrorToken:
			return
		case html.StartTagToken:
			name, _ := z.TagName()
			if string(name) == tag {
				depth++
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			if string(name) == tag {
				depth--
			}
		}
	}
}

// textDoc keeps only the text of src: one paragraph per block-level break.
func textDoc(src string) *html.Node {
	doc := &html.Node{Type: html.DocumentNode}
	h := &html.Node{Type: html.ElementNode, Data: "html", DataAtom: atom.Html}
	body := &html.Node{Type: html.ElementNode, Data: "body", DataAtom: atom.Body}
	doc.AppendChild(h)
	h.AppendChild(body)
	z := html.NewTokenizer(strings.NewReader(src))
	var cur strings.Builder
	flushP := func() {
		t := strings.TrimSpace(cur.String())
		cur.Reset()
		if t == "" {
			return
		}
		p := &html.Node{Type: html.ElementNode, Data: "p", DataAtom: atom.P}
		p.AppendChild(&html.Node{Type: html.TextNode, Data: t})
		body.AppendChild(p)
	}
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		switch tt {
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			tag := string(name)
			if tt == html.StartTagToken && !voidTags[tag] {
				switch tag {
				case "head", "title", "textarea", "select":
					skipElement(z, tag)
					continue
				}
				if hiddenTag(tag, attrsOf(z, hasAttr)) {
					skipElement(z, tag)
					continue
				}
			}
			if blockTags[tag] || tag == "br" {
				flushP()
			}
		case html.TextToken:
			cur.Write(z.Text())
			cur.WriteByte(' ')
		}
	}
	flushP()
	return doc
}

// preorder calls fn on root and its descendants in document order. When fn
// returns false the node's children are skipped. It does not recurse, so
// any depth is safe.
func preorder(root *html.Node, fn func(*html.Node) bool) {
	if root == nil {
		return
	}
	n := root
	for {
		if fn(n) && n.FirstChild != nil {
			n = n.FirstChild
			continue
		}
		for n != root && n.NextSibling == nil {
			n = n.Parent
		}
		if n == root {
			return
		}
		n = n.NextSibling
	}
}

// postorder calls fn on root's descendants and then root, children before
// parents, without recursion. fn must not remove nodes.
func postorder(root *html.Node, fn func(*html.Node)) {
	if root == nil {
		return
	}
	n := root
	for n.FirstChild != nil {
		n = n.FirstChild
	}
	for {
		fn(n)
		if n == root {
			return
		}
		if n.NextSibling != nil {
			n = n.NextSibling
			for n.FirstChild != nil {
				n = n.FirstChild
			}
			continue
		}
		n = n.Parent
	}
}

func getAttr(n *html.Node, key string) (string, bool) {
	for _, a := range n.Attr {
		if a.Namespace == "" && a.Key == key {
			return a.Val, true
		}
	}
	return "", false
}

func attrOf(n *html.Node, key string) string {
	v, _ := getAttr(n, key)
	return v
}

func isTag(n *html.Node, tag string) bool {
	return n != nil && n.Type == html.ElementNode && n.Data == tag && n.Namespace == ""
}

// blockTags are elements that start a new block.
var blockTags = map[string]bool{
	"address": true, "article": true, "aside": true, "blockquote": true, "body": true, "center": true,
	"dd": true, "details": true, "dialog": true, "dir": true, "div": true, "dl": true, "dt": true,
	"fieldset": true, "figcaption": true, "figure": true, "footer": true, "form": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "header": true,
	"hgroup": true, "hr": true, "html": true, "legend": true, "li": true, "listing": true,
	"main": true, "menu": true, "nav": true, "ol": true, "p": true, "plaintext": true, "pre": true,
	"section": true, "summary": true, "table": true, "tbody": true, "td": true, "tfoot": true,
	"th": true, "thead": true, "tr": true, "ul": true, "xmp": true, "caption": true, "search": true,
}
