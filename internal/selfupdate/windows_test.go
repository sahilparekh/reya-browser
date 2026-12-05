//go:build windows

package selfupdate

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
)

// The tests' stand-in binaries are shell scripts, which Windows cannot run, and their archives
// hold a binary without the .exe suffix. Here the check reads what the script would print and
// how it would exit instead of running it, and archives are read for the plain name. The zip
// and .exe handling has tests of its own that run everywhere.
func init() {
	binaryName = BinaryName
	defaultCheck = scriptCheck
}

var (
	scriptEcho = regexp.MustCompile(`(?m)^echo "(.*)"$`)
	scriptExit = regexp.MustCompile(`(?m)^exit (\d+)$`)
)

func scriptCheck(_ context.Context, path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	out := ""
	if m := scriptEcho.FindSubmatch(b); m != nil {
		out = string(m[1])
	}
	if m := scriptExit.FindSubmatch(b); m != nil {
		if code, _ := strconv.Atoi(string(m[1])); code != 0 {
			return out, fmt.Errorf("exit status %d", code)
		}
	}
	if len(out) < len("reya-browser ") || out[:len("reya-browser ")] != "reya-browser " {
		return out, fmt.Errorf("printed %q, not a reya-browser version", out)
	}
	return out, nil
}
