package dashboard

import (
	"context"

	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/hitl/live"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// Operator is who the dashboard acts as: the person at this machine, who may pause, take over
// and resume any session.
var Operator = session.Caller{Owner: "dashboard", Human: true}

// thumbQuality is the JPEG quality of session list pictures.
const thumbQuality = 40

// ServiceBackend adapts a runtime service to Backend. privateTakeover hides the page from
// agents while a person who took a session over in the live view works in it.
func ServiceBackend(svc *runtime.Service, privateTakeover bool) Backend {
	return serviceBackend{svc: svc, private: privateTakeover}
}

type serviceBackend struct {
	svc     *runtime.Service
	private bool
}

func (b serviceBackend) Tab(id, tab string) (*cdp.Session, string, error) {
	return b.svc.LiveTab(id, tab)
}

func (b serviceBackend) Tabs(id string) ([]live.TabInfo, error) {
	res, err := b.svc.LiveTabs(id)
	if err != nil {
		return nil, err
	}
	out := make([]live.TabInfo, 0, len(res.Tabs))
	for _, t := range res.Tabs {
		out = append(out, live.TabInfo{ID: t.ID, URL: t.URL, Title: t.Title, Active: t.Active})
	}
	return out, nil
}

func (b serviceBackend) Paused(id string) (session.PauseInfo, bool) {
	return b.svc.Manager().PauseOf(id)
}

func (b serviceBackend) Changed(id string) (pause, done <-chan struct{}, ok bool) {
	s := b.svc.Manager().Lookup(id)
	if s == nil {
		return nil, nil, false
	}
	return s.PauseChanged(), s.Done(), true
}

// Take gives a session to the person in the live view. A session that is not paused is paused
// as a takeover. A session paused already (by an agent asking for help, a sign-in, a bot check)
// keeps its pause, so whoever waits on it still sees it end the usual way; either way the pause
// is then held for the person: the agent that started it can no longer resume it or close the
// session, and with private_takeover it hides the page from agents until it ends.
func (b serviceBackend) Take(ctx context.Context, id string) (session.PauseInfo, error) {
	mgr := b.svc.Manager()
	p, ok := mgr.PauseOf(id)
	if !ok {
		var err error
		p, _, err = mgr.Pause(ctx, Operator, id, session.PauseRequest{By: session.PauseByOperator,
			Kind: session.PauseTakeover, Reason: "a person took the session over in the live view", Private: b.private})
		if err != nil {
			return session.PauseInfo{}, err
		}
	}
	return mgr.HoldPause(id, p.ID, true, b.private)
}

// Release records that the person let go of a pause without ending it: it stays, held for them.
func (b serviceBackend) Release(id, pauseID string) {
	_, _ = b.svc.Manager().HoldPause(id, pauseID, false, false)
}

func (b serviceBackend) Handback(ctx context.Context, id string) (session.PauseInfo, error) {
	return b.svc.Manager().Resume(ctx, Operator, id)
}

func (b serviceBackend) Sessions() []session.Info { return b.svc.Manager().List(Operator).Sessions }

func (b serviceBackend) Pause(ctx context.Context, id, reason string, private bool) (session.PauseInfo, error) {
	p, _, err := b.svc.Manager().Pause(ctx, Operator, id, session.PauseRequest{By: session.PauseByOperator,
		Kind: session.PauseManual, Reason: reason, Private: private})
	return p, err
}

func (b serviceBackend) Resume(ctx context.Context, id string) (session.PauseInfo, error) {
	return b.svc.Manager().Resume(ctx, Operator, id)
}

func (b serviceBackend) Events(id string, since uint64, limit int) ([]events.Event, uint64) {
	evs, next, _ := b.svc.Bus().ReadSince(events.Filter{Session: id, Private: true, Stale: true}, since, limit)
	return evs, next
}

func (b serviceBackend) SecretRequests() []runtime.SecretRequest { return b.svc.SecretRequests() }

func (b serviceBackend) ProvideSecret(id string, value []byte, domains []string) (runtime.SecretRequest, string, error) {
	return b.svc.ProvideSecret(id, value, domains)
}

func (b serviceBackend) Vault() (Vault, error) {
	v, err := b.svc.Vault()
	if v == nil {
		return nil, err
	}
	return v, nil
}

func (b serviceBackend) SecretsSource() string { return b.svc.SecretsSource() }

func (b serviceBackend) Thumbnail(ctx context.Context, id string) ([]byte, error) {
	return b.svc.Thumbnail(ctx, id, thumbQuality)
}

func (b serviceBackend) Mask(s string) string { return b.svc.Mask(s) }
