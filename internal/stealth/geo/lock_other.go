//go:build !(darwin || linux || freebsd || netbsd || openbsd || dragonfly || windows)

package geo

import "context"

// lockDir has no cross-process lock on this platform; fetches within one
// process are still shared.
func lockDir(ctx context.Context, path string) (func(), error) {
	return func() {}, ctx.Err()
}
