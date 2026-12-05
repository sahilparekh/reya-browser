package runtime

import (
	"fmt"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Closing a session ends its open requests: they leave the listing and cannot be answered.
func TestSessionCloseCancelsItsRequests(t *testing.T) {
	svc, v, _, _ := review10Service(t)
	openTestRequest(svc, "sr_gone", "GONE_PASS", []string{"app.test"}, time.Now().Add(time.Hour))
	svc.hitl.mu.Lock()
	done := svc.hitl.reqs["sr_gone"].done
	svc.hitl.mu.Unlock()
	svc.cancelRequests("s_work")
	select {
	case <-done:
	default:
		t.Fatal("the waiter of the request was not woken")
	}
	if n := len(svc.SecretRequests()); n != 0 {
		t.Errorf("%d requests still listed", n)
	}
	if _, _, err := svc.ProvideSecret("sr_gone", []byte("Late-Answer-1234"), nil); err == nil {
		t.Error("a request of a closed session was answered")
	}
	if _, err := v.Describe("GONE_PASS"); err == nil {
		t.Error("the late answer was stored")
	}
}

// The service as a whole keeps at most maxOpenTotal requests open, whatever the sessions.
func TestOpenRequestsHaveAServiceWideCap(t *testing.T) {
	svc, _, _, _ := review10Service(t)
	exp := time.Now().Add(time.Hour)
	for i := range maxOpenTotal {
		openTestRequest(svc, fmt.Sprintf("sr_%d", i), fmt.Sprintf("P_%d", i), []string{"app.test"}, exp)
		svc.hitl.mu.Lock()
		svc.hitl.reqs[fmt.Sprintf("sr_%d", i)].SessionID = fmt.Sprintf("s_%d", i)
		svc.hitl.mu.Unlock()
	}
	svc.hitl.mu.Lock()
	_, err := svc.admitLocked("s_new", "new", "NEW_PASS", time.Now())
	svc.hitl.mu.Unlock()
	if action.CodeOf(err) != vault.CodeRequestLimit {
		t.Errorf("request %d opened: %v", maxOpenTotal+1, err)
	}
}
