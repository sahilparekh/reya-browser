package browser

import "github.com/sahilparekh/reya-browser/internal/action"

// Error codes owned by the browser package. They are carried in *action.Error.
const (
	// CodeNotFound: no usable browser binary and no Chrome for Testing fallback.
	CodeNotFound action.Code = "BROWSER_NOT_FOUND"
	// CodeVersionUnsupported: the browser found is older than MinChromeMajor.
	CodeVersionUnsupported action.Code = "BROWSER_VERSION_UNSUPPORTED"
	// CodeDownloadFailed: the Chrome for Testing download failed.
	CodeDownloadFailed action.Code = "BROWSER_DOWNLOAD_FAILED"
	// CodeChecksumMismatch: a downloaded archive did not match its pinned sha256.
	CodeChecksumMismatch action.Code = "BROWSER_CHECKSUM_MISMATCH"
	// CodeLaunchFailed: the browser process failed to start or exited during start-up.
	CodeLaunchFailed action.Code = "BROWSER_LAUNCH_FAILED"
	// CodeLaunchTimeout: no CDP handshake within the launch timeout.
	CodeLaunchTimeout action.Code = "BROWSER_LAUNCH_TIMEOUT"
	// CodeCrashed: the browser process died unexpectedly.
	CodeCrashed action.Code = "BROWSER_CRASHED"
	// CodeUnresponsive: the browser stopped answering health checks.
	CodeUnresponsive action.Code = "BROWSER_UNRESPONSIVE"
	// CodeDisplayUnavailable: headful launch on Linux without a display and without Xvfb.
	CodeDisplayUnavailable action.Code = "DISPLAY_UNAVAILABLE"
	// CodeDefaultChromeDir: the user-data-dir is Chrome's own default profile directory.
	CodeDefaultChromeDir action.Code = "PROFILE_IS_DEFAULT_CHROME_DIR"
	// CodeArgForbidden: an extra launch argument is on the never-add list (or test-only).
	CodeArgForbidden action.Code = "BROWSER_ARG_FORBIDDEN"
	// CodeArgInvalid: launch options are malformed (not a switch, relative user-data-dir, ...).
	CodeArgInvalid action.Code = "BROWSER_ARG_INVALID"
	// CodeEngineNotConfigured: a bring-your-own engine has no binary configured.
	CodeEngineNotConfigured action.Code = "ENGINE_NOT_CONFIGURED"
	// CodeEngineUnsupported: the engine is known but not available yet.
	CodeEngineUnsupported action.Code = "ENGINE_UNSUPPORTED"
	// CodeEngineLicenseDenied: a licensed engine refused to start (license exit codes).
	CodeEngineLicenseDenied action.Code = "ENGINE_LICENSE_DENIED"
)
