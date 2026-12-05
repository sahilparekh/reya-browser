package profile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/proc/fakechrome"
)

func TestMain(m *testing.M) {
	fakechrome.RunIfRequested()
	os.Exit(m.Run())
}

// newStore opens a store under a fresh temp root. The bus is returned for event checks.
func newStore(t *testing.T) (*Store, *events.Broker) {
	t.Helper()
	bus := events.New(events.Config{})
	t.Cleanup(bus.Close)
	s, err := Open(Options{Root: filepath.Join(t.TempDir(), "profiles"), Bus: bus})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s, bus
}

func mustCreate(t *testing.T, s *Store, name string) Info {
	t.Helper()
	i, err := s.Create(name, CreateOptions{})
	if err != nil {
		t.Fatalf("Create(%q): %v", name, err)
	}
	return i
}

func wantCode(t *testing.T, err error, code action.Code) {
	t.Helper()
	if got := action.CodeOf(err); got != code {
		t.Fatalf("error = %v (code %q), want code %q", err, got, code)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func present(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	return err == nil
}

// waitEvent waits for an event of type typ on sub and decodes its data.
func waitEvent(t *testing.T, sub events.Subscription, typ string) map[string]any {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case e, ok := <-sub.C():
			if !ok {
				t.Fatalf("subscription ended waiting for %s", typ)
			}
			if e.Type != typ {
				continue
			}
			var d map[string]any
			if err := json.Unmarshal(e.Data, &d); err != nil {
				t.Fatal(err)
			}
			return d
		case <-timeout:
			t.Fatalf("no %s event", typ)
		}
	}
}

func codeOf(err error) action.Code { return action.CodeOf(err) }
