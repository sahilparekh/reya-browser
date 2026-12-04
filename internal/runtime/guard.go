package runtime

import (
	"context"
	"sync"
	"time"

	"github.com/reya-ai/reya-browser/internal/action"
	"github.com/reya-ai/reya-browser/internal/vault"
)

// The evaluate guard: while a tab's current document holds a field that received a secret, no
// caller-supplied script runs on that tab and no raw page text is read from it. Script could read
// the value back in a form no masker recognises (reversed, sliced, encoded, or sent elsewhere).
// The guard is per tab and per document: it is set when a secret is typed and cleared when the
// tab's main frame loads a new document. Same-document navigations (history, fragments) keep it.

// secretDoc records the document of a tab that received a secret.
type secretDoc struct {
	loader  string // the main frame's loader id when the secret was typed
	pending bool   // the loader id was not readable then (a dialog was open); read it later
}

type evalGuard struct {
	mu   sync.Mutex
	tabs map[string]*secretDoc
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

// markSecret records that a secret is about to be typed into a tab's current document.
func (b *Browser) markSecret(ctx context.Context, tab string, dialogOpen bool) {
	d := &secretDoc{pending: true}
	if !dialogOpen {
		if id, err := b.loaderID(ctx, tab); err == nil && id != "" {
			d = &secretDoc{loader: id}
		}
	}
	b.guard.mu.Lock()
	defer b.guard.mu.Unlock()
	if b.guard.tabs == nil {
		b.guard.tabs = map[string]*secretDoc{}
	}
	if old := b.guard.tabs[tab]; old != nil && !d.pending && old.loader == d.loader {
		return
	}
	b.guard.tabs[tab] = d
}

// EvaluateGuard refuses caller-supplied script and raw reads on a tab ("" means the active tab)
// whose current document holds a field that received a secret.
func (b *Browser) EvaluateGuard(ctx context.Context, tab string) error {
	if tab == "" {
		tab = b.Tabs.ActiveTab()
	}
	b.guard.mu.Lock()
	d := b.guard.tabs[tab]
	b.guard.mu.Unlock()
	if d == nil {
		return nil
	}
	blocked := action.New(vault.CodeEvaluateBlocked,
		"a field on this page holds a secret, so scripts and raw reads are refused on this tab until it loads another page",
		"Submit the form or navigate away first; to look at the page meanwhile, use snapshot, and act with click or fill.")
	if _, err := b.Tabs.Target(tab); err != nil {
		b.guard.mu.Lock()
		delete(b.guard.tabs, tab)
		b.guard.mu.Unlock()
		return nil
	}
	if b.Tabs.Blocked(tab) != nil {
		return blocked // a dialog is open: the document cannot be read, so it cannot have changed for us
	}
	cur, err := b.loaderID(ctx, tab)
	if err != nil || cur == "" {
		return blocked
	}
	b.guard.mu.Lock()
	defer b.guard.mu.Unlock()
	if d != b.guard.tabs[tab] {
		return blocked // changed meanwhile; stay on the safe side
	}
	if d.pending {
		d.loader, d.pending = cur, false
		return blocked
	}
	if cur != d.loader {
		delete(b.guard.tabs, tab)
		return nil
	}
	return blocked
}
