//go:build windows

package httpapi

import (
	"fmt"
	"io/fs"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// checkOwner refuses a file whose owner is another user (or cannot be read).
func checkOwner(fi fs.FileInfo, path string) error {
	if osperm.OwnedByOther(path, fi) {
		return fmt.Errorf("httpapi: %s belongs to another user", path)
	}
	return nil
}
