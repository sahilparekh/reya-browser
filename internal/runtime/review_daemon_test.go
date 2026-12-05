package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// Secrets set for a session id never reach another session that reuses the name, whatever
// order the close, the new open and the hand-over run in, and lookups by name follow the live
// session. Run with -race.
func TestReviewHostSecretsByIDUnderChurn(t *testing.T) {
	h, _ := newHost(t)
	const name = "churn"
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for g := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				id := fmt.Sprintf("s_%d_%d", g, i)
				h.Open(id, name)
				val := fmt.Sprintf("Value-%d-%d-xyzzy", g, i)
				_ = h.Set(id, []HostSecret{{Name: "PW", Value: val, Domains: []string{"app.test"}}})
				h.Attach("owner", id)
				_ = h.List(name)
				_ = h.Knows(name, "PW")
				h.Forget(id)
				if h.Knows(id, "PW") || len(h.List(id)) != 0 {
					t.Errorf("%s still has secrets after Forget", id)
				}
				if err := h.Set(id, []HostSecret{{Name: "PW", Value: val, Domains: []string{"app.test"}}}); err == nil {
					t.Errorf("Set for closed %s accepted", id)
				}
			}
		}()
	}
	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()
	if h.Knows(name, "PW") {
		t.Error("a name whose sessions all closed still resolves to secrets")
	}

	// Close then reopen under the same name: the old hand-over is not visible to the new one.
	h.Open("s_old", "work2")
	if err := h.Set("s_old", []HostSecret{{Name: "PW", Value: "Old-Value-0001", Domains: []string{"app.test"}}}); err != nil {
		t.Fatal(err)
	}
	h.Open("s_new", "work2") // the new session registers before the old one's Forget ran
	if h.Knows("work2", "PW") {
		t.Error("the new session of the name sees the old session's secret")
	}
	h.Forget("s_old")
	if h.entry("work2", "PW") != nil {
		t.Error("lookup by name found a secret after the old session went")
	}
	if err := h.Set("s_new", []HostSecret{{Name: "PW", Value: "New-Value-0002", Domains: []string{"app.test"}}}); err != nil {
		t.Fatal(err)
	}
	if !h.Knows("work2", "PW") {
		t.Error("the live session's secret is not found by its name")
	}
}

// A session is listed (and found by the operator's hand-over route) as soon as it is created,
// in state "starting". A hand-over while its browser still starts is accepted, and the secret
// is there when the first page action runs.
func TestReviewHandOverRefusedWhileTheSessionStarts(t *testing.T) {
	root, err := os.MkdirTemp("", "rbrt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	dirs := config.Dirs{Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config"),
		Cache: filepath.Join(root, "cache"), Run: filepath.Join(root, "run"), Logs: filepath.Join(root, "logs")}
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off" // tests opt in to pacing and geolocation
	cfg.Secrets.Source = SourceHost
	release := make(chan struct{})
	resolve := func(ctx context.Context, _ string) (browser.Binary, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return browser.Binary{}, errors.New("no browser in this test")
	}
	svc, err := New(context.Background(), Options{Config: cfg, Dirs: dirs, NoVault: true, Resolve: resolve})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		svc.Close(ctx)
	})
	created := make(chan error, 1)
	go func() {
		_, _, err := svc.Manager().Create(context.Background(), session.Caller{Owner: "agent"}, session.Config{Name: "work"})
		created <- err
	}()
	defer func() {
		close(release)
		<-created
	}()
	var id string
	deadline := time.Now().Add(10 * time.Second)
	for id == "" {
		for _, i := range svc.Manager().List(session.Caller{Owner: "operator", Human: true}).Sessions {
			if i.Name == "work" {
				id = i.ID
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the session is not listed while it starts")
		}
		time.Sleep(5 * time.Millisecond)
	}
	err = svc.HostSecrets().Set(id, []HostSecret{{Name: "PW", Value: "Starting-Value-77", Domains: []string{"app.test"}}})
	if err != nil {
		t.Errorf("hand-over to a listed, starting session refused: %v", err)
		if strings.Contains(err.Error(), "closed") {
			t.Log("the operator is told the session closed")
		}
	}
}
