package page

import (
	"context"
	"image"
	"image/color"
	"image/draw"
	"slices"
	"strings"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/domsnapshot"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/shot"
	"github.com/sahilparekh/reya-browser/internal/snapshot"
)

// ScreenshotOptions are the parameters of Screenshot.
type ScreenshotOptions struct {
	// Scope is viewport (default), full or element.
	Scope shot.Scope
	// Locator is the element of an element capture.
	Locator
	// Format and Quality of the image; empty Format lets shot choose.
	Format  shot.Format
	Quality int
	// MaxDim caps the longer side in pixels, MaxBytes the encoded size.
	MaxDim, MaxBytes int
	// Hidden says what to do when the tab is in the background.
	Hidden shot.HiddenPolicy
	// Marks draws the @ref of every element an agent can act on.
	Marks bool
	// Timeout bounds the browser's capture calls; zero means shot's default.
	Timeout time.Duration
}

// Screenshot captures the tab. Every field that received secret characters in this page, and
// every node that renders a secret the page would hide in output (text, generated content,
// field values, attributes such as placeholders), is painted over together with the fields shot
// finds by itself (passwords, one-time codes, masked text); in a tab under the secret rules
// (fieldlock.go), so is every input and text area that holds text and every editable element. What is rendered is matched again at
// every measurement, before and after the capture, so a node the page replaces meanwhile fails
// the capture closed rather than showing. Text drawn into a canvas, an image or a video is not
// recognised. There is no unmasked capture. The result carries the page's URL and title, or the error (with the
// action codes shot returns).
func (p *Page) Screenshot(ctx context.Context, o ScreenshotOptions) (*shot.Image, *action.Result) {
	start := time.Now()
	ctx, unlock, err := p.lock(ctx)
	if err != nil {
		return nil, p.finish(action.Fail("screenshot", err), start)
	}
	defer unlock()
	r := &action.Result{Tool: "screenshot"}
	fail := func(err error) (*shot.Image, *action.Result) {
		r.Error = p.mapErr(err)
		return nil, p.finish(r, start)
	}
	if err := p.check(ctx); err != nil {
		return fail(err)
	}
	if open, msg := p.dialogOpen(); open {
		r.Error = action.DialogOpen(p.Mask(msg))
		return nil, p.finish(r, start)
	}
	so := shot.Options{Scope: o.Scope, Format: o.Format, Quality: o.Quality, MaxDim: o.MaxDim, MaxBytes: o.MaxBytes,
		Hidden: o.Hidden, Worlds: p.o.Worlds, Timeout: o.Timeout}
	if so.Scope == "" {
		so.Scope = shot.ScopeViewport
	}
	if so.Scope == shot.ScopeElement {
		sp, err := o.spec()
		if err != nil {
			return fail(err)
		}
		h, err := p.resolveWait(ctx, sp, 5*time.Second)
		if err != nil {
			return fail(err)
		}
		so.Element = &shot.Field{Session: h.sess, Node: cdproto.BackendNodeID(h.key.Backend)}
	}
	fields, err := p.sensitiveFields(ctx)
	if err != nil {
		return fail(action.Wrap(err, shot.CodeMaskFailed, "the fields that may show a secret could not be located, so no image was taken",
			"Retry; if it keeps failing, use snapshot instead."))
	}
	// In a tab under the secret rules every field that holds text, and every editable element,
	// is covered: the page may have put the secret in any of them (fieldlock.go).
	locked := p.UnderSecretRules(ctx)
	var styles []string
	if locked {
		styles = []string{userModify}
	}
	so.Sensitive = shot.Sensitive{Fields: fields, Children: p.childFrames, Worlds: p.o.Worlds, Styles: styles,
		Match: func(s *cdp.Session, d *domsnapshot.DocumentSnapshot, strs []string, root bool) []int {
			// A document's text is masked with the document's own address, read with it, and
			// with those of the documents that hold its frame; one inside a frame of another
			// site that has no address of its own is nobody's.
			mask := p.Mask
			if d != nil {
				at := ""
				if i := int(d.DocumentURL); i >= 0 && i < len(strs) {
					at = strs[i]
				}
				switch {
				case ownAddress(at):
					from := append([]string{at}, p.framesAbove(s, root)...)
					mask = func(text string) string { return p.MaskFrom(from, text) }
				case s != nil && s != p.s:
					mask = func(text string) string { return p.maskUnknown(text) }
				}
			}
			out := renderedMatches(d, strs, mask)
			if locked {
				out = append(out, filledFields(d, strs)...)
				out = append(out, editableHosts(d, strs)...)
				slices.Sort(out)
				out = slices.Compact(out)
			}
			return out
		}}
	if o.Marks {
		marks, err := p.marks(ctx)
		if err != nil {
			return fail(err)
		}
		so.Overlay = marks
	}
	img, err := shot.Capture(ctx, p.s, so)
	if err == nil {
		err = p.lookGuard(ctx) // asked again once the image is taken
	}
	if err != nil {
		return fail(err)
	}
	ns := p.navState(ctx)
	r.URL, r.Title = ns.url, ns.title
	return img, p.finish(r, start)
}

// framesAbove returns, marked as above (aboveFrom), the addresses of the documents that hold
// the frame of a document of session s: the session's own document, for one that is not it
// (root false), and the documents of the targets the session's frame is in, up to the page.
// One that cannot be told, and a page with no address of its own, is given as an address that
// names no site.
func (p *Page) framesAbove(s *cdp.Session, root bool) []string {
	var out []string
	add := func(u string) {
		v := aboveFrom + unknownFrom
		if ownAddress(u) {
			v = aboveFrom + u
		}
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	if s == nil {
		s = p.s
	}
	if p.o.Manager == nil {
		if !root || s != p.s {
			add("")
		}
		return out
	}
	t := p.o.Manager.BySession(s.ID())
	first := true
	for range 16 {
		if t == nil {
			add("")
			return out
		}
		info := t.Info()
		// A document with no address of its own in between is written by the ones above it.
		if !(first && root) && (ownAddress(info.URL) || info.Type == "page") {
			add(info.URL)
		}
		first = false
		if info.Type == "page" || info.ParentSession == "" {
			return out
		}
		t = p.o.Manager.BySession(info.ParentSession)
	}
	add("")
	return out
}

// Mask is everything the page hides in output: the output masker (whole values in every
// spelling), then the values put through fill where they may be shown as labels (showLocked).
func (p *Page) Mask(s string) string {
	if strings.TrimSpace(s) == "" {
		return s
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.showLocked(nil, s)
}

// filledFields returns the indexes of the inputs and text areas of a snapshot document that hold
// text. An input of a type that takes none (a check box, a radio button, a button, a slider, a
// colour or a file) is not one: what it shows is not text a page could put a value into.
func filledFields(d *domsnapshot.DocumentSnapshot, strs []string) []int {
	if d == nil || d.Nodes == nil {
		return nil
	}
	typeOf := func(node int) string {
		if node < 0 || node >= len(d.Nodes.Attributes) {
			return ""
		}
		attrs := d.Nodes.Attributes[node]
		for k := 0; k+1 < len(attrs); k += 2 {
			if n, v := int(attrs[k]), int(attrs[k+1]); n >= 0 && n < len(strs) && v >= 0 && v < len(strs) && strings.EqualFold(strs[n], "type") {
				return strings.ToLower(strings.TrimSpace(strs[v]))
			}
		}
		return ""
	}
	var out []int
	for _, rare := range []*domsnapshot.RareStringData{d.Nodes.InputValue, d.Nodes.TextValue} {
		if rare == nil {
			continue
		}
		for j, idx := range rare.Index {
			if j >= len(rare.Value) {
				continue
			}
			if v := rare.Value[j]; v < 0 || int(v) >= len(strs) || strs[v] == "" {
				continue
			}
			switch typeOf(int(idx)) {
			case "checkbox", "radio", "button", "submit", "reset", "file", "image", "range", "color", "hidden":
				continue
			}
			out = append(out, int(idx))
		}
	}
	return out
}

// userModify is the computed style that says whether an element's content can be edited: the
// browser sets it for contenteditable elements and for a document in design mode, and a style
// sheet can set it too. A capture under the secret rules asks for it (shot.Sensitive.Styles).
const userModify = "-webkit-user-modify"

// editableHosts returns the indexes of the elements of a snapshot document that are editable
// regions: those with a contenteditable attribute other than "false", those with the role of a
// text box or a search box, and the outermost elements whose content the browser lets a person
// edit, however that came about (the first computed style of the layout boxes, userModify).
func editableHosts(d *domsnapshot.DocumentSnapshot, strs []string) []int {
	if d == nil || d.Nodes == nil {
		return nil
	}
	str := func(i domsnapshot.StringIndex) string {
		if i < 0 || int(i) >= len(strs) {
			return ""
		}
		return strs[i]
	}
	var out []int
	for i, attrs := range d.Nodes.Attributes {
		for k := 0; k+1 < len(attrs); k += 2 {
			name, val := str(domsnapshot.StringIndex(attrs[k])), strings.TrimSpace(str(domsnapshot.StringIndex(attrs[k+1])))
			host := strings.EqualFold(name, "contenteditable") && !strings.EqualFold(val, "false")
			if strings.EqualFold(name, "role") {
				if roles := strings.Fields(strings.ToLower(val)); len(roles) > 0 {
					host = roles[0] == "textbox" || roles[0] == "searchbox"
				}
			}
			if host {
				out = append(out, i)
				break
			}
		}
	}
	if l := d.Layout; l != nil {
		writable := map[int]bool{}
		for li, st := range l.Styles {
			if li < len(l.NodeIndex) && len(st) > 0 && strings.HasPrefix(str(domsnapshot.StringIndex(st[0])), "read-write") {
				writable[int(l.NodeIndex[li])] = true
			}
		}
		for i := range writable {
			if i < 0 || i >= len(d.Nodes.ParentIndex) || !writable[int(d.Nodes.ParentIndex[i])] {
				out = append(out, i)
			}
		}
	}
	return out
}

// renderedMatches returns the indexes of the nodes of one snapshot document that show something
// mask hides: text and field values (textMatches, generated content included), any attribute
// value (placeholders, titles, alt text and whatever CSS attr() draws), and any text the layout
// renders. Text drawn into a canvas, an image or a video is not text here and is not recognised.
func renderedMatches(d *domsnapshot.DocumentSnapshot, strs []string, mask func(string) string) []int {
	if d == nil || d.Nodes == nil {
		return nil
	}
	out := textMatches(d, strs, mask)
	hides := func(i domsnapshot.StringIndex) bool {
		if i < 0 || int(i) >= len(strs) || strs[i] == "" {
			return false
		}
		return mask(strs[i]) != strs[i]
	}
	for i, attrs := range d.Nodes.Attributes {
		for k := 1; k < len(attrs); k += 2 {
			if hides(domsnapshot.StringIndex(attrs[k])) {
				out = append(out, i)
				break
			}
		}
	}
	if l := d.Layout; l != nil {
		for li, ti := range l.Text {
			if li < len(l.NodeIndex) && hides(ti) {
				out = append(out, int(l.NodeIndex[li]))
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// sensitiveFields returns the fields of the live documents of this tab that secret characters
// were typed into. What the page renders is matched by renderedMatches at every measurement.
func (p *Page) sensitiveFields(ctx context.Context) ([]shot.Field, error) {
	sessions := p.sessions()
	var out []shot.Field
	seen := map[shot.Field]bool{}
	add := func(f shot.Field) {
		if f.Session != nil && f.Node != 0 && !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}

	// Typed fields: find the session whose frame tree holds the field's document. A field of a
	// document that is gone has no pixels left.
	p.mu.Lock()
	typed := make([]snapshot.NodeKey, 0, len(p.secrets))
	for k := range p.secrets {
		typed = append(typed, k)
	}
	p.mu.Unlock()
	for _, k := range typed {
		for _, s := range sessions {
			loader, _, found, err := frameDoc(ctx, s, k.FrameID)
			if err != nil {
				continue
			}
			if found {
				if loader == k.LoaderID {
					add(shot.Field{Session: s, Node: cdproto.BackendNodeID(k.Backend)})
				}
				break
			}
		}
	}

	return out, nil
}

// textMatches returns the indexes of the nodes of one snapshot document whose text holds
// something mask hides: each text node, pseudo element (its generated text), input or textarea
// value mask changes, and each element whose joined
// text mask changes differently from its children's texts masked one by one (a value split by
// markup, which no child holds alone). Elements whose matches all lie inside one child are left
// to that child, so a secret in a paragraph does not cover the whole page.
func textMatches(d *domsnapshot.DocumentSnapshot, strs []string, mask func(string) string) []int {
	if d == nil || d.Nodes == nil {
		return nil
	}
	nt := d.Nodes
	n := len(nt.ParentIndex)
	if len(nt.NodeType) < n {
		return nil
	}
	str := func(i domsnapshot.StringIndex) string {
		if i < 0 || int(i) >= len(strs) {
			return ""
		}
		return strs[i]
	}
	// The generated text of pseudo elements, from the layout: it has no text node.
	gen := map[int]string{}
	if nt.PseudoType != nil && d.Layout != nil {
		pseudo := map[int]bool{}
		for _, i := range nt.PseudoType.Index {
			pseudo[int(i)] = true
		}
		for li, ti := range d.Layout.Text {
			if li < len(d.Layout.NodeIndex) {
				if i := int(d.Layout.NodeIndex[li]); pseudo[i] {
					gen[i] += str(ti)
				}
			}
		}
	}
	var out []int
	for _, rare := range []*domsnapshot.RareStringData{nt.InputValue, nt.TextValue} {
		if rare == nil {
			continue
		}
		for j, idx := range rare.Index {
			if j >= len(rare.Value) || idx < 0 || int(idx) >= n {
				continue
			}
			if v := str(rare.Value[j]); mask(v) != v {
				out = append(out, int(idx))
			}
		}
	}
	// Text of each subtree, children joined in document order. Parents come before their
	// children in the snapshot, so a reverse pass sees every child before its parent. Short
	// subtrees are compared whole; in a long one only the joins between children can hold a
	// value no child holds alone, so a window around each join is compared.
	kids := make([][]int, n)
	for i := n - 1; i >= 0; i-- {
		if p := nt.ParentIndex[i]; p >= 0 && int(p) < n && int(p) != i {
			kids[p] = append(kids[p], i)
		}
	}
	type sub struct {
		full, masked string // the whole text and its masked form, when at most maxWhole bytes
		head, tail   string // the first and last joinWindow bytes of the text
		size         int
	}
	const maxWhole, joinWindow = 4096, 512
	first := func(s string) string { return s[:min(len(s), joinWindow)] }
	last := func(s string) string { return s[max(0, len(s)-joinWindow):] }
	spans := func(a, b string) bool { return a != "" && b != "" && mask(a+b) != mask(a)+mask(b) }
	subs := make([]sub, n)
	for i := n - 1; i >= 0; i-- {
		g, generated := gen[i]
		switch {
		case nt.NodeType[i] == 3 || generated && len(kids[i]) == 0: // text, generated text
			t := g
			if !generated && i < len(nt.NodeValue) {
				t = str(nt.NodeValue[i])
			}
			me := sub{head: first(t), tail: last(t), size: len(t)}
			m := mask(t)
			if m != t {
				out = append(out, i)
			}
			if len(t) <= maxWhole {
				me.full, me.masked = t, m
			}
			subs[i] = me
			continue
		case nt.NodeType[i] == 1, nt.NodeType[i] == 11: // element, shadow root
		default:
			continue
		}
		size := 0
		for _, c := range kids[i] {
			size += subs[c].size
		}
		me := sub{size: size}
		flag := false
		if size <= maxWhole {
			var whole, parts strings.Builder
			// kids were collected in reverse; walk them back into document order.
			for j := len(kids[i]) - 1; j >= 0; j-- {
				c := subs[kids[i][j]]
				whole.WriteString(c.full)
				parts.WriteString(c.masked)
			}
			me.full = whole.String()
			me.masked = mask(me.full)
			me.head, me.tail = first(me.full), last(me.full)
			flag = me.masked != parts.String()
		} else {
			running := ""
			for j := len(kids[i]) - 1; j >= 0; j-- {
				c := subs[kids[i][j]]
				if c.size == 0 {
					continue
				}
				if me.head == "" {
					me.head = c.head
				}
				flag = flag || spans(running, c.head)
				if c.full != "" {
					running = last(running + c.full)
				} else {
					running = c.tail
				}
			}
			me.tail = running
		}
		subs[i] = me
		if flag {
			out = append(out, i)
		}
		for _, c := range kids[i] {
			subs[c] = sub{}
		}
	}
	return out
}

// marks returns an overlay that labels every element an agent can act on with its @ref.
func (p *Page) marks(ctx context.Context) (func(img *image.RGBA, m shot.Mapping), error) {
	raw, err := snapshot.Capture(ctx, p.s, snapshot.CaptureOptions{Children: p.childFrames})
	if err != nil {
		return nil, err
	}
	t := snapshot.Build(raw)
	p.reg.Observe(t.Docs)
	s := snapshot.Render(t, p.reg, snapshot.RenderOptions{Mode: snapshot.Interactive, Tab: p.o.Tab})
	type mark struct {
		label string
		r     snapshot.Rect
	}
	var ms []mark
	for _, ref := range s.Refs {
		n := s.Node(ref)
		if n == nil || !n.HasRect || !n.Visible || n.Rect.Area() == 0 {
			continue
		}
		r := n.Rect
		r.X += raw.ScrollX
		r.Y += raw.ScrollY
		ms = append(ms, mark{label: strings.TrimPrefix(snapshot.RefLabel(ref), "@"), r: r})
	}
	return func(img *image.RGBA, m shot.Mapping) {
		for _, mk := range ms {
			a := m.ToImage(shot.Point{X: mk.r.X, Y: mk.r.Y})
			b := m.ToImage(shot.Point{X: mk.r.X + mk.r.W, Y: mk.r.Y + mk.r.H})
			drawMark(img, image.Rect(int(a.X), int(a.Y), int(b.X), int(b.Y)), mk.label)
		}
	}, nil
}

var (
	markLine  = color.RGBA{R: 0xe0, G: 0x1b, B: 0x84, A: 0xff}
	markLabel = color.RGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
)

// drawMark outlines box and writes label in a filled tag at its top-left corner.
func drawMark(img *image.RGBA, box image.Rectangle, label string) {
	bounds := img.Bounds()
	line := image.NewUniform(markLine)
	for _, edge := range []image.Rectangle{
		image.Rect(box.Min.X, box.Min.Y, box.Max.X, box.Min.Y+2), image.Rect(box.Min.X, box.Max.Y-2, box.Max.X, box.Max.Y),
		image.Rect(box.Min.X, box.Min.Y, box.Min.X+2, box.Max.Y), image.Rect(box.Max.X-2, box.Min.Y, box.Max.X, box.Max.Y),
	} {
		draw.Draw(img, edge.Intersect(bounds), line, image.Point{}, draw.Src)
	}
	face := basicfont.Face7x13
	w := font.MeasureString(face, label).Ceil() + 4
	tag := image.Rect(box.Min.X, box.Min.Y, box.Min.X+w, box.Min.Y+14).Intersect(bounds)
	if tag.Empty() {
		return
	}
	draw.Draw(img, tag, line, image.Point{}, draw.Src)
	d := font.Drawer{Dst: img, Src: image.NewUniform(markLabel), Face: face,
		Dot: fixed.P(tag.Min.X+2, tag.Min.Y+11)}
	d.DrawString(label)
}
