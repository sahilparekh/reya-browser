package page

import (
	"context"
	"net/url"
	"strings"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/domsnapshot"
)

// Facts is a compact, rendered view of the tab's main document for recognising walls: what a
// visitor sees, read from the browser's layout without running page script.
type Facts struct {
	URL   string
	Title string
	// Text is the rendered text in document order, at most MaxFactsText bytes, masked.
	Text string
	// FrameURLs are the addresses of rendered iframes; ScriptURLs those of script elements.
	FrameURLs  []string
	ScriptURLs []string
	// PasswordField is true when a rendered, non-empty-sized password input is on the page.
	PasswordField bool
}

// MaxFactsText bounds Facts.Text.
const MaxFactsText = 16 << 10

// maxFactsURLs bounds each URL list.
const maxFactsURLs = 64

// Facts reads the tab's main document from a layout snapshot. Text that holds a secret is
// masked like every other output of the page.
func (p *Page) Facts(ctx context.Context) (Facts, error) {
	ctx, unlock, err := p.lock(ctx)
	if err != nil {
		return Facts{}, err
	}
	defer unlock()
	if err := p.check(ctx); err != nil {
		return Facts{}, err
	}
	var f Facts
	ns := p.navState(ctx)
	f.URL, f.Title = ns.url, ns.title
	if open, _ := p.dialogOpen(); open {
		return f, nil
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	snap, err := cdproto.Call(cctx, p.s, domsnapshot.CaptureSnapshot, domsnapshot.CaptureSnapshotParams{ComputedStyles: []string{}})
	if err != nil {
		return f, err
	}
	if err := p.lookGuard(ctx); err != nil {
		return Facts{}, err
	}
	// The text is masked with the address of the document it was read from, read with it.
	var from []string
	if len(snap.Documents) > 0 {
		d := snap.Documents[0]
		factsOf(&f, d, snap.Strings)
		if i := int(d.DocumentURL); i >= 0 && i < len(snap.Strings) && ownAddress(snap.Strings[i]) {
			from = []string{snap.Strings[i]}
		}
	}
	p.mu.Lock()
	f.Text = p.showLocked(from, f.Text)
	f.Title = p.showLocked(from, f.Title)
	p.mu.Unlock()
	return f, nil
}

// factsOf fills f from one snapshot document: the text of its layout objects, the src of its
// rendered iframes and of its script elements, and whether a password input is laid out.
func factsOf(f *Facts, d *domsnapshot.DocumentSnapshot, strs []string) {
	if d == nil || d.Nodes == nil {
		return
	}
	str := func(i domsnapshot.StringIndex) string {
		if i < 0 || int(i) >= len(strs) {
			return ""
		}
		return strs[i]
	}
	nt := d.Nodes
	n := len(nt.NodeName)
	base, _ := url.Parse(str(d.BaseURL))
	if base == nil || base.Host == "" {
		base, _ = url.Parse(str(d.DocumentURL))
	}
	resolve := func(s string) string {
		s = strings.TrimSpace(s)
		if s == "" {
			return ""
		}
		if base != nil {
			if u, err := base.Parse(s); err == nil {
				return u.String()
			}
		}
		return s
	}
	attr := func(i int, name string) string {
		if i >= len(nt.Attributes) {
			return ""
		}
		a := nt.Attributes[i]
		for j := 0; j+1 < len(a); j += 2 {
			if strings.EqualFold(str(domsnapshot.StringIndex(a[j])), name) {
				return str(domsnapshot.StringIndex(a[j+1]))
			}
		}
		return ""
	}
	// Scripts are never laid out: every script element counts.
	for i := 0; i < n && len(f.ScriptURLs) < maxFactsURLs; i++ {
		if strings.EqualFold(str(nt.NodeName[i]), "SCRIPT") {
			if u := resolve(attr(i, "src")); u != "" {
				f.ScriptURLs = append(f.ScriptURLs, u)
			}
		}
	}
	if d.Layout == nil {
		return
	}
	lt := d.Layout
	var text strings.Builder
	for k, idx := range lt.NodeIndex {
		i := int(idx)
		if i < 0 || i >= n {
			continue
		}
		sized := k < len(lt.Bounds) && len(lt.Bounds[k]) >= 4 && lt.Bounds[k][2] > 0 && lt.Bounds[k][3] > 0
		switch strings.ToUpper(str(nt.NodeName[i])) {
		case "IFRAME", "FRAME":
			if sized && len(f.FrameURLs) < maxFactsURLs {
				if u := resolve(attr(i, "src")); u != "" {
					f.FrameURLs = append(f.FrameURLs, u)
				}
			}
		case "INPUT":
			if sized && strings.EqualFold(attr(i, "type"), "password") {
				f.PasswordField = true
			}
		}
		if k < len(lt.Text) && text.Len() < MaxFactsText {
			if t := str(lt.Text[k]); strings.TrimSpace(t) != "" {
				if text.Len() > 0 {
					text.WriteByte(' ')
				}
				text.WriteString(t)
			}
		}
	}
	s := text.String()
	if len(s) > MaxFactsText {
		s = s[:MaxFactsText] // a rune cut in two is dropped below
	}
	f.Text = strings.ToValidUTF8(s, "")
}
