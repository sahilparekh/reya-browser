package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/reya-ai/reya-browser/internal/action"
	"github.com/reya-ai/reya-browser/internal/cdp"
	"github.com/reya-ai/reya-browser/internal/targets"
	"github.com/reya-ai/reya-browser/internal/vault"
)

// Two rules keep a secret away from script the agent writes.
//
// The evaluate guard: while any tab of the session holds a secret, no caller-supplied script
// runs and no raw page text is read on any tab that can reach that tab's documents (see
// reach.go). Script could read the value back in a form no masker recognises (reversed,
// sliced, encoded, or sent elsewhere).
//
// The scripted-document rule: a secret is not typed into a tab while a document the agent ran
// script in (eval, in any world) is current in a tab that can reach it. That script could have
// left a listener behind that copies the value into the title or the page text, transformed.
// The mark lasts as long as the document: a new document clears it, and a document restored
// from the back-forward cache keeps its loader id, so it comes back scripted.
//
// Residual risk: only the document is tracked. Script that persists beyond the document — a
// service worker the agent registered, or code a page loads from storage the agent's script
// wrote — survives a reload or navigation and is not tracked by either rule.
//
// Secrets typed into fields are tracked by the page engine per document (Page.HoldsSecret).
// Prompt answers are typed by the runtime, not the page engine, so the guard records those
// itself, by the main frame's loader id. Same-document navigations keep a loader id.

// tabDoc follows the documents of one tab: the main frame's loader id, and which documents
// received a prompt answer holding a secret or ran agent script.
type tabDoc struct {
	tgt    *targets.Target
	remove func()
	loader string // the main frame's loader id as last seen; "" not known yet

	prompts       []string // loaders that received a secret prompt answer
	promptPending bool     // a secret answer went to a document whose loader was not known
	scripted      []string // loaders in which agent script ran
	scriptedAny   bool     // agent script ran in a document whose loader could not be read
}

// maxDocs bounds the loaders remembered per tab and kind; the browser keeps fewer pages than
// this in its back-forward cache.
const maxDocs = 32

type evalGuard struct {
	mu   sync.Mutex
	tabs map[string]*tabDoc
}

func remember(list []string, loader string) []string {
	if slices.Contains(list, loader) {
		return list
	}
	list = append(list, loader)
	if len(list) > maxDocs {
		list = list[len(list)-maxDocs:]
	}
	return list
}

// watch returns the document record of a tab, following its main frame's navigations from the
// first call on.
func (b *Browser) watch(tab string) (*tabDoc, error) {
	tg, err := b.Tabs.Target(tab)
	if err != nil {
		return nil, err
	}
	b.guard.mu.Lock()
	d := b.guard.tabs[tab]
	if d != nil && d.tgt == tg {
		b.guard.mu.Unlock()
		return d, nil
	}
	b.guard.mu.Unlock()

	nd := &tabDoc{tgt: tg}
	remove := tg.Session().OnEvent("Page.frameNavigated", func(ev cdp.Event) {
		var e struct {
			Frame struct {
				ParentID string `json:"parentId"`
				LoaderID string `json:"loaderId"`
			} `json:"frame"`
		}
		if json.Unmarshal(ev.Params, &e) != nil || e.Frame.ParentID != "" || e.Frame.LoaderID == "" {
			return
		}
		b.guard.mu.Lock()
		nd.loader = e.Frame.LoaderID
		b.guard.mu.Unlock()
	})
	b.guard.mu.Lock()
	if b.guard.tabs == nil {
		b.guard.tabs = map[string]*tabDoc{}
	}
	cur := b.guard.tabs[tab]
	if cur != nil && cur.tgt == tg {
		b.guard.mu.Unlock()
		remove()
		return cur, nil
	}
	if cur != nil && cur.remove != nil {
		defer cur.remove() // the tab has another target now: its documents are gone
	}
	nd.remove = remove
	b.guard.tabs[tab] = nd
	b.guard.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = b.mainLoader(ctx, tab)
	}()
	return nd, nil
}

// mainLoader returns the loader id of a tab's main frame: it changes with every new document,
// stays the same across same-document navigations, and comes back with a document restored from
// the back-forward cache.
func (b *Browser) mainLoader(ctx context.Context, tab string) (string, error) {
	d, err := b.watch(tab)
	if err != nil {
		return "", err
	}
	b.guard.mu.Lock()
	l := d.loader
	b.guard.mu.Unlock()
	if l != "" {
		return l, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var res struct {
		FrameTree struct {
			Frame struct {
				LoaderID string `json:"loaderId"`
			} `json:"frame"`
		} `json:"frameTree"`
	}
	if err := d.tgt.Session().Call(ctx, "Page.getFrameTree", nil, &res); err != nil {
		return "", err
	}
	if res.FrameTree.Frame.LoaderID == "" {
		return "", fmt.Errorf("no loader id")
	}
	b.guard.mu.Lock()
	defer b.guard.mu.Unlock()
	if d.loader == "" { // a navigation seen meanwhile is newer
		d.loader = res.FrameTree.Frame.LoaderID
	}
	return d.loader, nil
}

// knownLoader returns the main loader last seen for a tab without asking the page (which cannot
// answer while a dialog is open).
func (b *Browser) knownLoader(tab string) string {
	d, err := b.watch(tab)
	if err != nil {
		return ""
	}
	b.guard.mu.Lock()
	defer b.guard.mu.Unlock()
	return d.loader
}

// markPrompt records that a prompt on tab is being answered with a secret, in the document that
// is current now. The page cannot be asked while the prompt is open; when its loader was not
// seen yet, the next check takes the document current then.
func (b *Browser) markPrompt(tab string) {
	l := b.knownLoader(tab)
	b.guard.mu.Lock()
	defer b.guard.mu.Unlock()
	d := b.guard.tabs[tab]
	if d == nil {
		d = &tabDoc{}
		if b.guard.tabs == nil {
			b.guard.tabs = map[string]*tabDoc{}
		}
		b.guard.tabs[tab] = d
	}
	if l == "" {
		d.promptPending = true
		return
	}
	d.prompts = remember(d.prompts, l)
}

// MarkScripted records that agent script is about to run in a tab's current document. Call it
// after the evaluate guard passed and before the script runs.
func (b *Browser) MarkScripted(ctx context.Context, tab string) {
	if tab == "" {
		tab = b.Tabs.ActiveTab()
	}
	l, err := b.mainLoader(ctx, tab)
	b.guard.mu.Lock()
	defer b.guard.mu.Unlock()
	d := b.guard.tabs[tab]
	if d == nil {
		return // the tab is gone
	}
	if err != nil || l == "" {
		d.scriptedAny = true // cannot tell which document: stay scripted
		return
	}
	d.scripted = remember(d.scripted, l)
}

// docState answers, for a tab's current document, whether it holds a prompt answer with a
// secret and whether agent script ran in it. Unsure means yes.
func (b *Browser) docState(ctx context.Context, tab string) (prompt, scripted bool) {
	b.guard.mu.Lock()
	d := b.guard.tabs[tab]
	if d == nil {
		b.guard.mu.Unlock()
		return false, false
	}
	marked := len(d.prompts) > 0 || d.promptPending || len(d.scripted) > 0 || d.scriptedAny
	b.guard.mu.Unlock()
	if !marked {
		return false, false
	}
	if b.Tabs.Blocked(tab) != nil {
		// A dialog is open: use the loader last seen, the page cannot be asked.
		l := b.knownLoader(tab)
		b.guard.mu.Lock()
		defer b.guard.mu.Unlock()
		if l == "" {
			return len(d.prompts) > 0 || d.promptPending, len(d.scripted) > 0 || d.scriptedAny
		}
		return d.promptPending || slices.Contains(d.prompts, l), d.scriptedAny || slices.Contains(d.scripted, l)
	}
	l, err := b.mainLoader(ctx, tab)
	b.guard.mu.Lock()
	defer b.guard.mu.Unlock()
	if err != nil || l == "" {
		return len(d.prompts) > 0 || d.promptPending, len(d.scripted) > 0 || d.scriptedAny
	}
	if d.promptPending {
		d.prompts, d.promptPending = remember(d.prompts, l), false
	}
	return slices.Contains(d.prompts, l), d.scriptedAny || slices.Contains(d.scripted, l)
}

// guardedTabs returns the tabs of the session that matter to the two rules: those whose page
// holds a secret, and those whose current document is scripted.
func (b *Browser) guardedTabs(ctx context.Context) (holders, scripted []string) {
	type entry struct {
		tab string
		ok  bool
	}
	seen := map[string]bool{}
	b.mu.Lock()
	var held []entry
	for tab, e := range b.pages {
		tg, err := b.Tabs.Target(tab)
		held = append(held, entry{tab, err == nil && tg == e.tgt && e.p.HoldsSecret()})
	}
	b.mu.Unlock()
	for _, e := range held {
		if e.ok {
			holders = append(holders, e.tab)
			seen[e.tab] = true
		}
	}
	b.guard.mu.Lock()
	var tabs []string
	for tab := range b.guard.tabs {
		tabs = append(tabs, tab)
	}
	b.guard.mu.Unlock()
	for _, tab := range tabs {
		if _, err := b.Tabs.Target(tab); err != nil {
			b.forget(tab)
			continue
		}
		p, s := b.docState(ctx, tab)
		if p && !seen[tab] {
			holders = append(holders, tab)
		}
		if s {
			scripted = append(scripted, tab)
		}
	}
	return holders, scripted
}

// forget drops the record of a tab that closed.
func (b *Browser) forget(tab string) {
	b.guard.mu.Lock()
	d := b.guard.tabs[tab]
	delete(b.guard.tabs, tab)
	b.guard.mu.Unlock()
	if d != nil && d.remove != nil {
		d.remove()
	}
}

func evaluateBlocked(here bool) error {
	if here {
		return action.New(vault.CodeEvaluateBlocked,
			"a field on this page holds a secret, so scripts and raw reads are refused on this tab until it loads another page",
			"Submit the form or navigate away first; to look at the page meanwhile, use snapshot, and act with click or fill.")
	}
	return action.New(vault.CodeEvaluateBlocked,
		"another tab of this session holds a secret, and this tab can reach that page (it opened it, was opened by it, or is on the same site), so scripts and raw reads are refused here",
		"Submit the form or leave that page first; to look at this page meanwhile, use snapshot, and act with click or fill.")
}

// EvaluateGuard refuses caller-supplied script and raw reads on a tab ("" means the active tab)
// that can reach a document holding a secret.
func (b *Browser) EvaluateGuard(ctx context.Context, tab string) error {
	if tab == "" {
		tab = b.Tabs.ActiveTab()
	}
	if _, err := b.Tabs.Target(tab); err != nil {
		b.forget(tab)
		return nil // the caller reports the missing tab
	}
	holders, _ := b.guardedTabs(ctx)
	if len(holders) == 0 {
		return nil
	}
	r := b.reacher(ctx)
	for _, h := range holders {
		if r.reaches(tab, h) {
			return evaluateBlocked(h == tab)
		}
	}
	return nil
}

// scriptedGuard refuses a secret for tab while a scripted document is current in a tab that can
// reach it.
func (b *Browser) scriptedGuard(ctx context.Context, tab string) error {
	_, scripted := b.guardedTabs(ctx)
	if len(scripted) == 0 {
		return nil
	}
	r := b.reacher(ctx)
	for _, s := range scripted {
		if r.reaches(s, tab) {
			where := ""
			if s != tab {
				where = "tab " + s
			}
			return action.SecretDocumentScripted(where)
		}
	}
	return nil
}
