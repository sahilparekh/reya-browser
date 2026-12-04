package markdown

import (
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// Forms are summarised, never reproduced: what fields there are and what
// the buttons say. Control values (typed text, value attributes of fields,
// textarea content, which option is selected) are never written. The only
// value attribute read is a submit or reset button's caption.

const (
	maxFormFields   = 15
	maxSelectShown  = 5
	maxControlLabel = 60
)

// summarizeForm reports whether a form is short enough to be written as a
// one-line summary. A form that wraps real content (some sites put the
// whole page in one) is rendered as content instead.
func (r *renderer) summarizeForm(form *html.Node) bool {
	controls, other := 0, 0
	preorder(form, func(n *html.Node) bool {
		if r.dropped(n) {
			return false
		}
		switch n.Type {
		case html.TextNode:
			other += visibleLen(n.Data)
			return false
		case html.ElementNode:
		default:
			return true
		}
		switch n.Data {
		case "input", "select", "textarea", "button":
			controls++
			return false
		case "label", "legend", "option", "h1", "h2", "h3", "h4", "h5", "h6", "a":
			return false
		}
		return true
	})
	return controls > 0 && other < 200
}

// formSummary writes `[form "Title": field, field, submit "Go"]`.
func (r *renderer) formSummary(form *html.Node) string {
	title := r.esc(clip(r.m(r.ariaName(form)), maxControlLabel))
	var fields []string
	radios := map[string]int{} // group name → index in fields
	radioOpts := map[int][]string{}
	var links []string
	preorder(form, func(n *html.Node) bool {
		if r.dropped(n) || n.Type != html.ElementNode {
			return n.Type == html.DocumentNode
		}
		switch n.Data {
		case "legend", "h1", "h2", "h3", "h4", "h5", "h6":
			if title == "" {
				title, _ = r.inlineText(n, inlHeading, 0)
				title = clip(title, maxControlLabel)
			}
			return false
		case "a":
			in := r.newInline(inlHeading)
			in.link(n, 0)
			if s, _, _ := in.done(); s != "" && len(links) < 3 {
				links = append(links, s)
			}
			return false
		case "input", "select", "textarea", "button":
			if typ := inputType(n); typ == "radio" {
				name := attrOf(n, "name")
				label := r.controlLabel(n)
				if i, ok := radios[name]; ok && name != "" {
					radioOpts[i] = append(radioOpts[i], label)
					return false
				}
				group := r.groupLabel(n)
				if group == "" {
					group = name
				}
				radios[name] = len(fields)
				radioOpts[len(fields)] = []string{label}
				fields = append(fields, group)
				return false
			}
			if d := r.describe(n); d != "" {
				fields = append(fields, d)
			}
			return false
		}
		return true
	})
	for i := range fields {
		if opts, ok := radioOpts[i]; ok {
			fields[i] = strings.TrimSpace(fields[i] + " (radio: " + joinCapped(opts, maxSelectShown) + ")")
		}
	}
	if len(fields) == 0 {
		return ""
	}
	if len(fields) > maxFormFields {
		fields = append(fields[:maxFormFields], "+"+strconv.Itoa(len(fields)-maxFormFields)+" more")
	}
	head := "form"
	if r.plain {
		head = "Form"
	}
	if title != "" {
		head += " “" + title + "”"
	}
	s := head + ": " + strings.Join(fields, ", ")
	if len(links) > 0 {
		s += "; links: " + strings.Join(links, ", ")
	}
	return "[" + s + "]"
}

func joinCapped(items []string, n int) string {
	if len(items) <= n {
		return strings.Join(items, ", ")
	}
	return strings.Join(items[:n], ", ") + ", +" + strconv.Itoa(len(items)-n) + " more"
}

// controlInline is a control outside a summarised form.
func (r *renderer) controlInline(n *html.Node) string {
	d := r.describe(n)
	if d == "" {
		return ""
	}
	return "[" + d + "]"
}

func inputType(n *html.Node) string {
	switch n.Data {
	case "select", "textarea":
		return n.Data
	case "button":
		t := strings.ToLower(strings.TrimSpace(attrOf(n, "type")))
		if t == "" {
			t = "submit"
			if !insideForm(n) {
				t = "button"
			}
		}
		if t != "reset" && t != "button" {
			t = "submit"
		}
		return "button-" + t
	}
	t := strings.ToLower(strings.TrimSpace(attrOf(n, "type")))
	switch t {
	case "", "text":
		return "text"
	case "search", "email", "password", "tel", "url", "number", "date", "datetime-local", "month", "week",
		"time", "color", "range", "file", "checkbox", "radio", "submit", "reset", "button", "image", "hidden":
		return t
	}
	return "text"
}

func insideForm(n *html.Node) bool {
	for p := n.Parent; p != nil; p = p.Parent {
		if isTag(p, "form") {
			return true
		}
	}
	return attrOf(n, "form") != ""
}

// describe says what a control is: `Email (email)`, `submit "Sign in"`,
// `Country (select: France, Spain, +3 more)`. Never its value.
func (r *renderer) describe(n *html.Node) string {
	typ := inputType(n)
	switch typ {
	case "hidden":
		return ""
	case "submit", "reset", "button", "image":
		caption := ""
		if typ == "image" {
			caption = attrOf(n, "alt")
			typ = "submit"
		}
		if caption == "" {
			// The caption of a button input is its value attribute; it is
			// page text, not user input.
			caption = attrOf(n, "value")
		}
		if caption == "" {
			caption = r.ariaName(n)
		}
		if caption == "" && typ != "button" {
			caption = map[string]string{"submit": "Submit", "reset": "Reset"}[typ]
		}
		return button(typ, r.m(caption), r.plain)
	case "button-submit", "button-reset", "button-button":
		caption, _ := r.inlineText(n, inlPlainLink, 0)
		if caption == "" {
			caption = r.ariaName(n)
		}
		return button(strings.TrimPrefix(typ, "button-"), r.m(caption), r.plain)
	}
	label := r.controlLabel(n)
	if _, req := getAttr(n, "required"); req && label != "" {
		label += "*"
	}
	switch typ {
	case "select":
		var opts []string
		preorder(n, func(c *html.Node) bool {
			if isTag(c, "option") && !r.dropped(c) {
				if t := cleanRunes(collapse(textOf(c))); t != "" {
					opts = append(opts, r.esc(clip(r.m(t), 40)))
				} else if l := attrOf(c, "label"); l != "" {
					opts = append(opts, r.esc(clip(r.m(cleanRunes(collapse(l))), 40)))
				}
				return false
			}
			return true
		})
		kind := "select"
		if _, multi := getAttr(n, "multiple"); multi {
			kind = "multi-select"
		}
		if len(opts) > 0 {
			kind += ": " + joinCapped(opts, maxSelectShown)
		}
		return strings.TrimSpace(label + " (" + kind + ")")
	}
	return strings.TrimSpace(label + " (" + typ + ")")
}

func button(typ, caption string, plain bool) string {
	caption = collapse(caption)
	if caption == "" {
		return typ
	}
	if !plain {
		caption = escapeText(caption, false)
	}
	return typ + " “" + clip(caption, maxControlLabel) + "”"
}

func (r *renderer) esc(s string) string { return escapeText(s, r.plain) }

// ariaName is aria-label, aria-labelledby or title (not escaped).
func (r *renderer) ariaName(n *html.Node) string {
	if v := cleanRunes(collapse(attrOf(n, "aria-label"))); v != "" {
		return v
	}
	if ids := strings.Fields(attrOf(n, "aria-labelledby")); len(ids) > 0 {
		var parts []string
		for _, id := range ids {
			if el := r.d.ids[id]; el != nil {
				if t := r.labelText(el); t != "" {
					parts = append(parts, t)
				}
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, " ")
		}
	}
	if v := cleanRunes(collapse(attrOf(n, "title"))); v != "" {
		return v
	}
	return ""
}

// controlLabel finds a field's label: aria, <label for>, an enclosing
// label, then placeholder, title and name.
func (r *renderer) controlLabel(n *html.Node) string {
	return r.esc(clip(r.m(r.rawLabel(n)), maxControlLabel))
}

func (r *renderer) rawLabel(n *html.Node) string {
	if v := r.ariaName(n); v != "" {
		return v
	}
	if id := attrOf(n, "id"); id != "" {
		if l := r.d.labels[id]; l != nil {
			if t := r.labelText(l); t != "" {
				return t
			}
		}
	}
	for p := n.Parent; p != nil; p = p.Parent {
		if isTag(p, "label") {
			if t := r.labelText(p); t != "" {
				return t
			}
			break
		}
	}
	for _, k := range []string{"placeholder", "name"} {
		if v := cleanRunes(collapse(attrOf(n, k))); v != "" {
			return v
		}
	}
	return ""
}

// groupLabel is the legend of a radio button's fieldset.
func (r *renderer) groupLabel(n *html.Node) string {
	for p := n.Parent; p != nil; p = p.Parent {
		if v := r.ariaName(p); v != "" && (isTag(p, "fieldset") || attrOf(p, "role") == "radiogroup") {
			return r.esc(clip(r.m(v), maxControlLabel))
		}
		if isTag(p, "fieldset") {
			for c := p.FirstChild; c != nil; c = c.NextSibling {
				if isTag(c, "legend") {
					s, _ := r.inlineText(c, inlHeading, 0)
					return clip(s, maxControlLabel)
				}
			}
			return ""
		}
		if isTag(p, "form") {
			return ""
		}
	}
	return ""
}

// labelText is a label's text without the text of controls inside it.
func (r *renderer) labelText(l *html.Node) string {
	var b strings.Builder
	preorder(l, func(c *html.Node) bool {
		if r.dropped(c) {
			return false
		}
		switch c.Type {
		case html.TextNode:
			b.WriteString(c.Data)
			b.WriteByte(' ')
		case html.ElementNode:
			switch c.Data {
			case "input", "select", "textarea", "button":
				return false
			}
		}
		return true
	})
	return cleanRunes(collapse(b.String()))
}
