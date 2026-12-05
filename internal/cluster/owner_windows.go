//go:build windows

package cluster

import (
	"fmt"
	"io/fs"
	"os"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// openFlags open a file. Windows has no O_NOFOLLOW: links are refused by the checks before and
// after opening.
const openFlags = os.O_RDONLY

func isLoop(error) bool { return false }

// checkOwner refuses a file whose owner is another user (or cannot be read).
func checkOwner(fi fs.FileInfo, path string) error {
	if osperm.OwnedByOther(path, fi) {
		return fmt.Errorf("%s belongs to another user", path)
	}
	return nil
}
