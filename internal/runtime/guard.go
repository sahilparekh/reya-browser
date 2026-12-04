package runtime

import (
	"context"
	"sync"
	"time"

	"github.com/reya-ai/reya-browser/internal/action"
	"github.com/reya-ai/reya-browser/internal/vault"
)

// The evaluate guard: while a tab's page holds a secret, no caller-supplied script runs on that
// tab and no raw page text is read from it. Script could read the value back in a form no
// masker recognises (reversed, sliced, encoded, or sent elsewhere).
//
// Secrets typed into fields are tracked by the page engine per document (Page.HoldsSecret): the
// block lasts as long as such a document is in the page, and a document restored from the
// back-forward cache brings it back. Prompt answers are typed by the runtime, not the page
// engine, so the guard records those itself: per tab, until the tab's main frame loads a new
// document (same-document navigations keep it).

// promptDoc records the document of a tab whose prompt() received a secret.
type promptDoc struct {
	loader  string // the main frame's loader id after the answer
	pending bool   // not readable while the prompt was open; read at the next check
}

type evalGuard struct {
	mu   sync.Mutex
	tabs map[string]*promptDoc
}

// loaderID returns the loader id of a tab's main frame: it changes with every new document and
// stays the same across same-document navigations.
func (b *Browser) loaderID(ctx context.Context, tab string) (string, error) {
	tg, err := b.Tabs.Target(tab)
	if err != nil {
		return "", err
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
	if err := tg.Session().Call(ctx, "Page.getFrameTree", nil, &res); err != nil {
		return "", err
	}
	return res.FrameTree.Frame.LoaderID, nil
}

// markPrompt records that a prompt on tab is being answered with a secret. The tab's document
// cannot be read while the prompt is open; the next check reads it.
func (b *Browser) markPrompt(tab string) {
	b.guard.mu.Lock()
	defer b.guard.mu.Unlock()
	if b.guard.tabs == nil {
		b.guard.tabs = map[string]*promptDoc{}
	}
	b.guard.tabs[tab] = &promptDoc{pending: true}
}

func evaluateBlocked() error {
	return action.New(vault.CodeEvaluateBlocked,
		"a field on this page holds a secret, so scripts and raw reads are refused on this tab until it loads another page",
		"Submit the form or navigate away first; to look at the page meanwhile, use snapshot, and act with click or fill.")
}

// EvaluateGuard refuses caller-supplied script and raw reads on a tab ("" means the active tab)
// whose page holds a secret.
func (b *Browser) EvaluateGuard(ctx context.Context, tab string) error {
	if tab == "" {
		tab = b.Tabs.ActiveTab()
	}
	if _, err := b.Tabs.Target(tab); err != nil {
		b.guard.mu.Lock()
		delete(b.guard.tabs, tab)
		b.guard.mu.Unlock()
		return nil
	}
	if p, _, err := b.Page(tab); err == nil && p.HoldsSecret() {
		return evaluateBlocked()
	}
	b.guard.mu.Lock()
	d := b.guard.tabs[tab]
	b.guard.mu.Unlock()
	if d == nil {
		return nil
	}
	if b.Tabs.Blocked(tab) != nil {
		return evaluateBlocked() // a dialog is open: the document cannot have changed for us
	}
	cur, err := b.loaderID(ctx, tab)
	if err != nil || cur == "" {
		return evaluateBlocked()
	}
	b.guard.mu.Lock()
	defer b.guard.mu.Unlock()
	if d != b.guard.tabs[tab] {
		return evaluateBlocked() // changed meanwhile; stay on the safe side
	}
	if d.pending {
		d.loader, d.pending = cur, false
		return evaluateBlocked()
	}
	if cur != d.loader {
		delete(b.guard.tabs, tab)
		return nil
	}
	return evaluateBlocked()
}
