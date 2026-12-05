package page

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
)

// fakeNavPage is a Page on a scripted fake browser, enough to run p.navigate.
func fakeNavPage(t *testing.T) (*Page, *cdptest.Browser, context.Context) {
	t.Helper()
	conn, fake := cdptest.Start(t, cdp.Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	s, err := fake.Attach(ctx, conn, "", "S1", "page")
	if err != nil {
		t.Fatal(err)
	}
	return &Page{s: s, log: slog.New(slog.DiscardHandler)}, fake, ctx
}

func navOnce(ctx context.Context, p *Page, u string) (*action.Result, error) {
	r := &action.Result{Tool: "navigate"}
	nl := &navLimit{deadline: time.Now().Add(15 * time.Second), timeout: 15 * time.Second, url: u}
	return r, p.navigate(ctx, r, u, nl)
}

func navFailure(errText string) map[string]any {
	return map[string]any{"frameId": "F1", "loaderId": "L1", "errorText": errText}
}

// A navigation the browser aborted because its certificate verifier changed is sent again,
// and the second attempt's success is the only outcome the caller sees.
func TestNavigateRetriesCertVerifierChanged(t *testing.T) {
	p, fake, ctx := fakeNavPage(t)
	fake.Respond("Page.navigate", navFailure("net::ERR_CERT_VERIFIER_CHANGED"))
	fake.Handle("Page.navigate", func(cdptest.Request) (any, error) {
		return map[string]any{"frameId": "F1", "loaderId": "L2"}, nil
	})
	r, err := navOnce(ctx, p, "https://app.test/r2/opener")
	if err != nil {
		t.Fatalf("navigate: %v", err)
	}
	if r.Error != nil || len(r.Notices) != 0 {
		t.Fatalf("result carries the aborted attempt: %+v", r)
	}
	if n := fake.Count("Page.navigate"); n != 2 {
		t.Fatalf("Page.navigate sent %d times, want 2", n)
	}
	for _, req := range fake.Requests() {
		if req.Method != "Page.navigate" {
			continue
		}
		var params struct {
			URL string `json:"url"`
		}
		if err := req.Decode(&params); err != nil || params.URL != "https://app.test/r2/opener" {
			t.Fatalf("attempt sent %+v (%v)", params, err)
		}
	}
}

// When every attempt is aborted, the retries are bounded and the error says what happened.
func TestNavigateCertVerifierChangedGivesUp(t *testing.T) {
	p, fake, ctx := fakeNavPage(t)
	fake.Handle("Page.navigate", func(cdptest.Request) (any, error) {
		return navFailure("net::ERR_CERT_VERIFIER_CHANGED"), nil
	})
	_, err := navOnce(ctx, p, "https://app.test/")
	e := action.AsError(err)
	if e == nil || e.Code != action.CodeNavigationFailed {
		t.Fatalf("error = %v", err)
	}
	if strings.Contains(e.Hint, "certificate is invalid") || !strings.Contains(e.Hint, "reconfiguring its certificate checks") {
		t.Fatalf("hint = %q", e.Hint)
	}
	if n := fake.Count("Page.navigate"); n != 1+navRetries {
		t.Fatalf("Page.navigate sent %d times, want %d", n, 1+navRetries)
	}
}

// Other failures, certificate errors included, are reported at once.
func TestNavigateDoesNotRetryOtherErrors(t *testing.T) {
	for _, errText := range []string{
		"net::ERR_CERT_AUTHORITY_INVALID",
		"net::ERR_CERT_DATE_INVALID",
		"net::ERR_CERT_COMMON_NAME_INVALID",
		"net::ERR_NETWORK_CHANGED",
		"net::ERR_CONNECTION_REFUSED",
	} {
		t.Run(errText, func(t *testing.T) {
			p, fake, ctx := fakeNavPage(t)
			fake.Handle("Page.navigate", func(cdptest.Request) (any, error) { return navFailure(errText), nil })
			_, err := navOnce(ctx, p, "https://app.test/")
			if action.CodeOf(err) != action.CodeNavigationFailed {
				t.Fatalf("error = %v", err)
			}
			if n := fake.Count("Page.navigate"); n != 1 {
				t.Fatalf("Page.navigate sent %d times, want 1", n)
			}
			if strings.HasPrefix(errText, "net::ERR_CERT_") && !strings.Contains(action.AsError(err).Hint, "certificate is invalid") {
				t.Fatalf("hint = %q", action.AsError(err).Hint)
			}
		})
	}
}

// A navigation that carried a body, such as a form POST, is never sent again.
func TestNavigateRetryOnlyForGET(t *testing.T) {
	if !retryNavError("GET", "net::ERR_CERT_VERIFIER_CHANGED") {
		t.Fatal("a GET aborted by a verifier change is not retried")
	}
	for _, m := range []string{"POST", "PUT", "PATCH", "DELETE", ""} {
		if retryNavError(m, "net::ERR_CERT_VERIFIER_CHANGED") {
			t.Errorf("a %q navigation would be retried", m)
		}
	}
	if retryNavError("GET", "net::ERR_CERT_AUTHORITY_INVALID") {
		t.Error("an invalid certificate would be retried")
	}
}

// No retry starts when the navigation's time is nearly up.
func TestNavigateNoRetryPastDeadline(t *testing.T) {
	p, fake, ctx := fakeNavPage(t)
	fake.Handle("Page.navigate", func(cdptest.Request) (any, error) {
		return navFailure("net::ERR_CERT_VERIFIER_CHANGED"), nil
	})
	r := &action.Result{Tool: "navigate"}
	nl := &navLimit{deadline: time.Now().Add(navRetryDelay / 2), timeout: time.Second, url: "https://app.test/"}
	if err := p.navigate(ctx, r, "https://app.test/", nl); action.CodeOf(err) != action.CodeNavigationFailed {
		t.Fatalf("error = %v", err)
	}
	if n := fake.Count("Page.navigate"); n != 1 {
		t.Fatalf("Page.navigate sent %d times, want 1", n)
	}
}
