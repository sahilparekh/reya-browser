package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/webhook"
)

// The operator's webhook commands. Endpoints are configuration (webhooks.urls); these commands
// list them, print or rotate their signing secrets, and send a test delivery. None of them is an
// agent tool, and the service has no route that changes or reveals an endpoint's secret.

const webhookUsage = `usage:
  reya-browser webhook list          list the configured endpoints (id, scheme and host, events)
  reya-browser webhook secret ID     print the signing secret of an endpoint, for its receiver
  reya-browser webhook rotate        replace the signing key: every endpoint's secret changes
  reya-browser webhook test ID       send a signed webhook.test event through the running service
`

func runWebhook(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || helpRequested(args) {
		// None of these subcommands has flags: -h anywhere asks for this usage, before the
		// configuration is read or the service is asked.
		fmt.Fprint(stdout, webhookUsage)
		return 0
	}
	cmd := "webhook " + args[0]
	loaded, dirs, code := loadForService(cmd, stderr)
	if code != 0 {
		return code
	}
	w := loaded.Config.Webhooks
	specs, err := webhook.Specs(w.URLs, w.Events, w.AllowHTTP)
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
		return 1
	}
	keys := webhook.NewKeys(filepath.Join(dirs.Data, webhook.KeyFile))
	find := func(id string) bool {
		for _, s := range specs {
			if webhook.EndpointID(s.URL) == id {
				return true
			}
		}
		return false
	}
	switch args[0] {
	case "list":
		if len(args) != 1 {
			fmt.Fprint(stderr, webhookUsage)
			return 2
		}
		if len(specs) == 0 {
			fmt.Fprintln(stdout, "no webhook endpoints are configured (webhooks.urls)")
			return 0
		}
		for _, s := range specs {
			fmt.Fprintf(stdout, "%s  %s\n    events: %s\n", webhook.EndpointID(s.URL), webhook.MaskURL(s.URL), strings.Join(s.Events, ", "))
		}
		return 0
	case "secret":
		if len(args) != 2 {
			fmt.Fprint(stderr, webhookUsage)
			return 2
		}
		if !find(args[1]) {
			fmt.Fprintf(stderr, "reya-browser %s: no configured endpoint has the id %q; see `reya-browser webhook list`\n", cmd, oneLine(args[1], 40))
			return 1
		}
		if err := keys.Ensure(); err != nil {
			fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
			return 1
		}
		sec, err := keys.Secret(args[1])
		if err != nil {
			fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
			return 1
		}
		fmt.Fprintln(stdout, string(sec))
		return 0
	case "rotate":
		if len(args) != 1 {
			fmt.Fprint(stderr, webhookUsage)
			return 2
		}
		if err := keys.Rotate(); err != nil {
			fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
			return 1
		}
		fmt.Fprintln(stdout, "the webhook signing key was replaced: every endpoint has a new secret from its next delivery on;")
		fmt.Fprintln(stdout, "give each receiver its new secret (`reya-browser webhook secret ID`)")
		return 0
	case "test":
		if len(args) != 2 {
			fmt.Fprint(stderr, webhookUsage)
			return 2
		}
		ctx, cancel := context.WithTimeout(context.Background(), w.Timeout.Std()+10*time.Second)
		defer cancel()
		r, code := operatorCall(ctx, cmd, http.MethodPost, "/v1/webhooks/"+url.PathEscape(args[1])+"/test", nil, stderr)
		if code != 0 {
			return code
		}
		var res webhook.TestResult
		if raw, ok := r.Data.(json.RawMessage); ok {
			_ = json.Unmarshal(raw, &res)
		}
		if res.OK {
			fmt.Fprintf(stdout, "delivered to %s: %d in %d ms\n", res.Endpoint, res.Status, res.MS)
			return 0
		}
		fmt.Fprintf(stdout, "not delivered to %s: %s\n", res.Endpoint, res.Error)
		return 1
	default:
		fmt.Fprint(stderr, webhookUsage)
		return 2
	}
}
