package shot

import (
	"errors"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Error codes. Every error Capture returns is an *action.Error with one of
// these codes (or action.CodeTabHidden, action.CodeNotVisible,
// action.CodeInvalidArgs), wrapping one of the sentinel errors below.
const (
	// CodeFailed: the browser could not capture, or the image could not be
	// made small enough.
	CodeFailed action.Code = "SCREENSHOT_FAILED"
	// CodeTimeout: the browser did not deliver the image in time.
	CodeTimeout action.Code = "SCREENSHOT_TIMEOUT"
	// CodeMaskFailed: the sensitive areas could not be located reliably,
	// so no image is returned.
	CodeMaskFailed action.Code = "SCREENSHOT_MASK_FAILED"
)

// Sentinel errors, for errors.Is.
var (
	// ErrMaskFailed: measuring the sensitive areas failed, or they kept
	// moving while the image was captured. No image is returned.
	ErrMaskFailed = errors.New("shot: sensitive areas could not be located reliably")
	// ErrTabHidden: the tab is in the background of its window.
	ErrTabHidden = errors.New("shot: the tab is hidden")
	// ErrTimeout: the capture did not finish in time.
	ErrTimeout = errors.New("shot: capture timed out")
	// ErrTooLarge: the image stays over MaxBytes at the smallest size.
	ErrTooLarge = errors.New("shot: image too large")
	// ErrNotRendered: the element has no box to capture.
	ErrNotRendered = errors.New("shot: element not rendered")
	// ErrCapture: the browser refused or failed the capture.
	ErrCapture = errors.New("shot: capture failed")
)

func maskFailed(cause error, msg string) *action.Error {
	return action.Wrap(errors.Join(ErrMaskFailed, cause), CodeMaskFailed, msg,
		"Wait for the page to settle (wait for the field to stop moving), then take the screenshot again; or use snapshot.")
}
