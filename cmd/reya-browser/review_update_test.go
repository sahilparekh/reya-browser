package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/selfupdate"
)

// A release whose archive (checksum-valid) holds a binary that reports another version is
// installed anyway: update prints only a warning, reports updated=true and "→ 0.3.0", and the
// service restart is told the new version is 0.3.0, so status then shows a confusing state.
func TestReviewUpdateAcceptsBinaryReportingOtherVersion(t *testing.T) {
	f := newUpdateFixture(t, "0.2.0", "v0.3.0", 0)
	f.rs.archives["0.3.0"] = tarGz(t, "reya-browser", fakeBinary("0.1.0", 0))
	code, out, errOut := f.run("--yes")
	if code == 0 && strings.Contains(f.content(t), "reya-browser 0.1.0") {
		t.Errorf("a binary reporting 0.1.0 was installed as 0.3.0 (exit 0); stdout %q stderr %q restarts %v", out, errOut, f.restarts)
	}
}

// The cached "latest" is not tied to the channel it came from: after switching update.channel
// from beta back to stable, status and doctor keep announcing a pre-release for up to a day,
// while `update` (stable) calls the same binary up to date or refuses.
func TestReviewUpdateNoticeIgnoresChannel(t *testing.T) {
	data := t.TempDir()
	dirs := config.Dirs{Data: data}
	cfg := config.Config{Update: config.Update{Check: true, Channel: "stable"}}
	old := version
	version = "0.2.0"
	t.Cleanup(func() { version = old })
	b, _ := json.Marshal(selfupdate.CheckState{CheckedAt: time.Now(), Latest: "0.3.0-rc.1"})
	if err := os.WriteFile(filepath.Join(data, selfupdate.CheckFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if s := updateStatusLine(cfg, dirs); s != "" {
		t.Errorf("on the stable channel, status announces a pre-release: %q", s)
	}
}
