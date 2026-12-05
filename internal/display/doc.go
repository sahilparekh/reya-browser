// Package display finds or provides the screen a headed browser opens its
// windows on.
//
// On macOS there is always a display. On Linux, Detect decides whether a
// usable one exists: DISPLAY names an X server whose socket answers, or
// WAYLAND_DISPLAY names a Wayland socket that answers. A variable that is set
// but leads nowhere (a stale DISPLAY after an SSH session ended) does not
// count.
//
// A Manager gives headed sessions a display according to display.mode:
//
//   - auto: the native display when there is one; otherwise a virtual X
//     display (Xvfb) when Xvfb is installed; otherwise the headed start fails
//     with DISPLAY_XVFB_NOT_FOUND and a hint naming the package to install.
//     A headed session is never quietly started headless instead.
//   - native: the native display only; without one a headed start fails with
//     DISPLAY_UNAVAILABLE.
//   - virtual: always a virtual display, even when a native one exists.
//   - off: the environment is used as it is.
//
// Headless sessions never get a display.
//
// # Virtual displays
//
// Each virtual display is one Xvfb process. It is started with -displayfd, so
// the server itself picks a free display number and says so once it accepts
// connections (no lock-file probing, which races with other X servers);
// -nolisten tcp, so it is reachable only through its Unix socket; -noreset, so
// it keeps running between clients; and -auth with an Xauthority file holding
// a random MIT-MAGIC-COOKIE-1, written by this package (no xauth binary is
// needed). The file lives in a private (0700) directory of its own under the
// run directory, and the browser gets it as XAUTHORITY. Before a display is
// handed out, an X connection set-up with that cookie must succeed.
//
// Xvfb runs in its own process group. On Linux the kernel sends it SIGTERM if
// the process that started it dies (the parent-death signal is bound to the
// starting thread, so that goroutine stays locked to its thread for the life
// of the server). Stop sends SIGTERM to the group, then SIGKILL, and removes
// the instance directory and, after a forced end, the socket and lock file
// the server left in /tmp when the lock file names that server.
//
// Each instance is described by a record in its directory: the server's pid
// and start time, its executable, its Xauthority path, and the pid and start
// time of the process that owns it. A Manager reaps instances left by a
// previous process that crashed: only when the owner is gone, and only after
// the recorded pid is verified to be that same Xvfb (start time, executable,
// and its -auth argument); a pid that cannot be verified is never signalled.
// The records are also what `reya-browser status` lists.
//
// # Sharing and screen sizes
//
// With display.share (the default) sessions share displays, counted by
// reference; the last session to leave stops the server. With display.size
// "auto" (the default) a display has the size of the persona screen of the
// session that needs it, and sessions share a display only when their persona
// screens have the same size: a session whose persona has another screen gets
// another display. Then screen.width and screen.height, the window and the
// display agree, unless the persona screen is outside the sizes a display can
// have (a phone's, say): that session gets a display of the default size. With
// an explicit display.size every session shares displays of that size. A
// session whose persona screen differs from its display is told so in a
// notice, pages see the display's size as the screen, and a persona window
// larger than the display is clamped to it. Without display.share each session
// gets a display of its own.
//
// # Crashes
//
// An Xvfb that exits on its own marks its display dead: Lost is closed, Err
// reports DISPLAY_LOST, display.failed is published (daemon-wide and for each
// session using it), and the next session gets a new server. The supervisor
// of each affected browser ends it with that error instead of restarting it on
// a display that is gone.
//
// # Without a window manager
//
// Xvfb is started without a window manager. Chrome then draws its own window
// frame (its toolbar makes the outer size larger than the viewport), and
// nothing moves, resizes or decorates its windows: they are as large and where
// Chrome was told. Window activation and focus are Chrome's own to manage
// without a window manager; the headed detection run on a virtual display in
// CI checks what pages see of the window. No person shares a virtual display,
// so sessions on one may always bring a background tab to the front (as
// headless ones do) instead of failing with TAB_HIDDEN when the window does
// not have the focus.
//
// # Events
//
// display.started, display.stopped and display.failed are published on the
// event bus with the display name (":N"), the server's pid, its size and
// depth and, for display.failed, the error and the sessions affected.
package display
