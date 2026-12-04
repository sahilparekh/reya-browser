//go:build darwin

package cookiestore

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
)

// macKeychainPassword reads the browser's "Safe Storage" password from the
// login Keychain with /usr/bin/security (no cgo). The first time, macOS
// shows a dialog asking the person to allow access; the call blocks until
// it is answered or ctx ends. Never called by tests.
func macKeychainPassword(ctx context.Context, b Brand) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "/usr/bin/security", "find-generic-password", "-w", "-s", b.Service, "-a", b.Account)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		// Do not echo the tool's output: on success it is the password.
		return nil, fmt.Errorf("%w: the Keychain item %q could not be read (%v)", ErrNoOSStore, b.Service, err)
	}
	pw := bytes.TrimRight(out.Bytes(), "\r\n")
	if len(pw) == 0 {
		return nil, fmt.Errorf("%w: the Keychain item %q is empty", ErrNoOSStore, b.Service)
	}
	return bytes.Clone(pw), nil
}

func linuxKeyringPassword(context.Context, Brand) ([]byte, error) {
	return nil, fmt.Errorf("%w: the Secret Service exists only on Linux", ErrNoOSStore)
}
