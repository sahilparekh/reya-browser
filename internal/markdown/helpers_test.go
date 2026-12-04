package markdown

import (
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// deepTree builds a document with depth nested divs and a paragraph at the
// bottom, deeper than the HTML parser would ever produce.
func deepTree(depth int) *html.Node {
	doc := &html.Node{Type: html.DocumentNode}
	body := &html.Node{Type: html.ElementNode, Data: "body", DataAtom: atom.Body}
	doc.AppendChild(body)
	cur := body
	for i := 0; i < depth; i++ {
		tag := "div"
		switch i % 4 {
		case 1:
			tag = "blockquote"
		case 2:
			tag = "b"
		case 3:
			tag = "li"
		}
		n := &html.Node{Type: html.ElementNode, Data: tag, DataAtom: atom.Lookup([]byte(tag))}
		cur.AppendChild(n)
		cur = n
	}
	cur.AppendChild(&html.Node{Type: html.TextNode, Data: "BOTTOM"})
	return doc
}
