package launcher

import (
	"slices"
	"testing"
)

// Webhook addresses often embed a token (the configuration reference says so, and logs show
// only their scheme and host). Given through the environment, they must not be handed on to
// the browser and the other programs the service starts.
func TestReviewWebhookURLEnvReachesBrowser(t *testing.T) {
	const kv = "REYA_BROWSER_WEBHOOKS_URLS=https://hooks.example.test/services/T000/B000/tokenvalue"
	got := InheritedEnv([]string{"PATH=/usr/bin", kv, "REYA_BROWSER_SERVER_API_TOKEN=x"})
	if slices.Contains(got, "REYA_BROWSER_SERVER_API_TOKEN=x") {
		t.Fatal("the API token is inherited")
	}
	if slices.Contains(got, kv) {
		t.Fatalf("a child process inherits %s", kv)
	}
}
