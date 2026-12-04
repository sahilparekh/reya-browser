package runtime

import (
	"os"
	goruntime "runtime"
)

// hasDisplay reports whether a browser window could be shown: always on macOS and Windows, and
// on other systems when an X11 or Wayland display is set.
func hasDisplay() bool {
	switch goruntime.GOOS {
	case "darwin", "windows":
		return true
	}
	return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
}
