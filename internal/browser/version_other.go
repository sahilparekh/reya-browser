//go:build !windows

package browser

import "errors"

// FileVersionOutput reads a browser's version without running it. Only Windows needs it
// (elsewhere `--version` answers); here it reports errors.ErrUnsupported.
func FileVersionOutput(string) (string, error) { return "", errors.ErrUnsupported }
