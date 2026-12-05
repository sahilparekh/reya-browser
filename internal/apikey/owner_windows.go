//go:build windows

package apikey

import (
	"fmt"
	"io/fs"
	"os"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// openFlags open the key file. Windows has no O_NOFOLLOW: links are refused by the checks
// before and after opening.
const openFlags = os.O_RDONLY

// checkOwner refuses a file whose owner is another user (or cannot be read).
func checkOwner(fi fs.FileInfo, path string) error {
	if osperm.OwnedByOther(path, fi) {
		return fmt.Errorf("apikey: %s belongs to another user", path)
	}
	return nil
}
