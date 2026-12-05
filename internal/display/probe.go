package display

import (
	"bufio"
	"bytes"
	"context"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// FindXvfb finds the Xvfb executable: configured when it is not empty, else Xvfb in PATH. The
// path returned is absolute with symbolic links resolved.
func FindXvfb(configured string) (string, error) { return findXvfb(configured) }

var xServerVersion = regexp.MustCompile(`X Server ([0-9][0-9.]*)`)

// XvfbVersion asks an Xvfb executable for its version (-version prints it and exits; no server
// starts). It returns "" when the answer cannot be read.
func XvfbVersion(ctx context.Context, path string) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, path, "-version").CombinedOutput()
	if m := xServerVersion.FindSubmatch(out); m != nil {
		return string(m[1])
	}
	// Some builds do not know -version and print a usage text instead: that is no version.
	if bytes.Contains(bytes.ToLower(out), []byte("unrecognized option")) {
		return ""
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" {
			if len(l) > 80 {
				l = l[:80]
			}
			return l
		}
	}
	return ""
}
