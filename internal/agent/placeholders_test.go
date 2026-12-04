package agent

import "testing"

// A new session's proxy may carry its login as placeholders; nothing else of the session tool may.
func TestPlaceholdersInSessionProxy(t *testing.T) {
	const ph = "http://<secret>PX</secret>@proxy.example:8080"
	if err := checkPlaceholders("session", map[string]any{"action": "create", "proxy": ph}); err != nil {
		t.Errorf("create with a placeholder proxy: %v", err)
	}
	for _, args := range []map[string]any{
		{"action": "configure", "proxy": ph},
		{"action": "create", "proxy_secret": "<secret>PX</secret>"},
		{"action": "create", "name": "<secret>PX</secret>"},
	} {
		if err := checkPlaceholders("session", args); err == nil {
			t.Errorf("%v: a placeholder was let through", args)
		}
	}
}
