//go:build !darwin && !linux

package cookiestore

import (
	"context"
	"fmt"
)

func macKeychainPassword(context.Context, Brand) ([]byte, error) {
	return nil, fmt.Errorf("%w: the Keychain exists only on macOS", ErrNoOSStore)
}

func linuxKeyringPassword(context.Context, Brand) ([]byte, error) {
	return nil, fmt.Errorf("%w: the Secret Service exists only on Linux", ErrNoOSStore)
}
