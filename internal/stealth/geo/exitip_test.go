package geo

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// echoUpstream stands in for the session's proxy: every dial, whatever the
// target, reaches the echo server, and the requested targets are recorded.
type echoUpstream struct {
	mu      sync.Mutex
	targets []string
	srv     *httptest.Server
	agents  []string
}

func newEchoUpstream(t *testing.T, answer func(path string) string) *echoUpstream {
	u := &echoUpstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.agents = append(u.agents, r.Header.Get("User-Agent"))
		u.mu.Unlock()
		a := answer(r.Host + r.URL.Path)
		if a == "500" {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(a))
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *echoUpstream) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	u.mu.Lock()
	u.targets = append(u.targets, addr)
	u.mu.Unlock()
	var d net.Dialer
	return d.DialContext(ctx, network, u.srv.Listener.Addr().String())
}

func TestExitIPGoesThroughTheDialer(t *testing.T) {
	up := newEchoUpstream(t, func(string) string { return "93.184.216.34\n" })
	ip, err := ExitIP(context.Background(), up.dial, ExitIPOptions{Endpoints: []string{"http://echo.test/"}})
	if err != nil {
		t.Fatal(err)
	}
	if ip.String() != "93.184.216.34" {
		t.Fatalf("ip = %v", ip)
	}
	up.mu.Lock()
	defer up.mu.Unlock()
	// The name went to the dialer unresolved: the proxy resolves it.
	if len(up.targets) != 1 || up.targets[0] != "echo.test:80" {
		t.Fatalf("dialed %v", up.targets)
	}
	if len(up.agents) != 1 || up.agents[0] != "" {
		t.Errorf("User-Agent sent: %q", up.agents)
	}
}

func TestExitIPParsing(t *testing.T) {
	answers := map[string]string{
		"a.test/":     "500",
		"b.test/":     "<html>your ip is 93.184.216.34</html>",
		"c.test/":     "10.0.0.7",
		"d.test/":     strings.Repeat(" ", 5000) + "93.184.216.34",
		"e.test/":     "100.64.0.9",
		"json.test/":  `{"ip":"2a00:1450:4001::1"}`,
		"list.test/":  `{"ip":"93.184.216.34, 1.1.1.1"}`,
		"orig.test/":  `{"origin":"93.184.216.34"}`,
		"num.test/":   `{"ip":5}`,
		"six.test/":   "2002:a00:1::1",
		"plain.test/": "93.184.216.34",
		"v4m.test/":   "::ffff:93.184.216.34",
	}
	up := newEchoUpstream(t, func(k string) string { return answers[k] })
	for _, ep := range []string{"a", "b", "c", "d", "e", "list", "orig", "num", "six"} {
		_, err := ExitIP(context.Background(), up.dial, ExitIPOptions{Endpoints: []string{"http://" + ep + ".test/"}})
		if !errors.Is(err, ErrExitIP) || action.CodeOf(err) != CodeExitIP {
			t.Errorf("%s: err = %v", ep, err)
		}
	}
	// Failing endpoints are skipped until one answers.
	ip, err := ExitIP(context.Background(), up.dial, ExitIPOptions{Endpoints: []string{"http://a.test/", "http://c.test/", "http://json.test/"}})
	if err != nil || ip.String() != "2a00:1450:4001::1" {
		t.Errorf("fallback: %v, %v", ip, err)
	}
	ip, err = ExitIP(context.Background(), up.dial, ExitIPOptions{Endpoints: []string{"http://v4m.test/"}})
	if err != nil || ip.String() != "93.184.216.34" || !ip.Is4() {
		t.Errorf("mapped answer: %v, %v", ip, err)
	}
}

func TestExitIPTimeout(t *testing.T) {
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, srv.Listener.Addr().String())
	}
	start := time.Now()
	_, err := ExitIP(context.Background(), dial, ExitIPOptions{Endpoints: []string{"http://slow.test/"}, Timeout: 200 * time.Millisecond})
	if !errors.Is(err, ErrExitIP) {
		t.Fatalf("err = %v", err)
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("took %v", el)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ExitIP(ctx, dial, ExitIPOptions{Endpoints: []string{"http://slow.test/"}}); !errors.Is(err, ErrExitIP) {
		t.Fatalf("cancelled: %v", err)
	}
}
