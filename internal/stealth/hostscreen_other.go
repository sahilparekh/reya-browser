//go:build !darwin

package stealth

import "context"

// readHostScreen is not implemented here: a Linux headful session runs on a
// virtual display sized like its persona's screen, or on the desktop's,
// which is read after launch.
func readHostScreen(context.Context) (Screen, bool) { return Screen{}, false }
