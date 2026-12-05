package agent

import (
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/session"
)

// A paused session says so in session get and list, and whether the page is hidden.
func TestSessionLineShowsThePause(t *testing.T) {
	info := session.Info{Name: "w", State: session.StateReady, Engine: "chrome",
		Paused: &session.PauseInfo{By: session.PauseByOperator, Kind: session.PauseLogin, AgeS: 42, Private: true}}
	line := sessionLine(info)
	if !strings.Contains(line, "paused by operator for 42s (login, page hidden)") {
		t.Errorf("line = %q", line)
	}
	info.Paused = nil
	if strings.Contains(sessionLine(info), "paused") {
		t.Errorf("an unpaused session reads as paused")
	}
}
