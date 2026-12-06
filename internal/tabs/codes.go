package tabs

import (
	"context"
	"errors"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Error codes returned by this package. A closed tab is reported with
// targets.CodeTabClosed (TAB_CLOSED).
const (
	// CodeInvalidArgs: a parameter is missing, malformed or out of range.
	CodeInvalidArgs action.Code = "INVALID_ARGS"
	// CodeTabNotFound: no tab has that id.
	CodeTabNotFound action.Code = "TAB_NOT_FOUND"
	// CodeTabSwitched: a ref from one tab was used after the active tab
	// changed to another.
	CodeTabSwitched action.Code = "TAB_SWITCHED"
	// CodeTabCloseFailed: the browser did not close the tab in time.
	CodeTabCloseFailed action.Code = "TAB_CLOSE_FAILED"
	// CodeDialogPending: the tab is blocked by a JavaScript dialog that waits
	// for an answer.
	CodeDialogPending action.Code = "DIALOG_PENDING"
	// CodeNoDialog: no pending dialog matches.
	CodeNoDialog action.Code = "NO_DIALOG"
	// CodeDialogKindMismatch: the action does not apply to that kind of
	// dialog (choose on a JavaScript dialog, text on a sign-in dialog …).
	CodeDialogKindMismatch action.Code = "DIALOG_KIND_MISMATCH"
	// CodeFedCMChooseAccount: accept was used on a sign-in dialog that lists
	// several accounts.
	CodeFedCMChooseAccount action.Code = "FEDCM_CHOOSE_ACCOUNT"
	// CodeFedCMAccountNotFound: no account of the sign-in dialog matches.
	CodeFedCMAccountNotFound action.Code = "FEDCM_ACCOUNT_NOT_FOUND"
	// CodeSecretRefused: dialog text named a secret that cannot be used
	// there.
	CodeSecretRefused action.Code = "AUTH_SECRET_REFUSED"
	// CodeUploadPathNotAllowed: a file is outside every upload root, on the
	// always-denied list, or one the session downloaded after it typed a
	// secret.
	CodeUploadPathNotAllowed action.Code = "UPLOAD_PATH_NOT_ALLOWED"
	// CodeUploadNotFound: a file does not exist.
	CodeUploadNotFound action.Code = "UPLOAD_NOT_FOUND"
	// CodeUploadNotAFile: a path is a directory, device, socket or pipe.
	CodeUploadNotAFile action.Code = "UPLOAD_NOT_A_FILE"
	// CodeUploadTooMany: more files than the input (or the limit) accepts.
	CodeUploadTooMany action.Code = "UPLOAD_TOO_MANY"
	// CodeUploadTooLarge: the files are larger than the limit.
	CodeUploadTooLarge action.Code = "UPLOAD_TOO_LARGE"
	// CodeUploadNoChooser: the element is not a file input and clicking it
	// opened no file chooser.
	CodeUploadNoChooser action.Code = "UPLOAD_NO_CHOOSER"
	// CodeUploadUnsupportedPicker: the page opened a file picker that is not
	// tied to an <input type=file> (the File System Access API).
	CodeUploadUnsupportedPicker action.Code = "UPLOAD_UNSUPPORTED_PICKER"
	// CodeElementNotFound: the element to upload into does not exist.
	CodeElementNotFound action.Code = "ELEMENT_NOT_FOUND"
	// CodeDownloadNotFound: no download has that id.
	CodeDownloadNotFound action.Code = "DOWNLOAD_NOT_FOUND"
	// CodeDownloadTimeout: no download finished in time.
	CodeDownloadTimeout action.Code = "DOWNLOAD_TIMEOUT"
	// CodeDownloadsOff: the session has no download directory.
	CodeDownloadsOff action.Code = "DOWNLOADS_OFF"
	// CodeDownloadDirInvalid: the session's download directory is a link,
	// not a directory, or not owned by this user.
	CodeDownloadDirInvalid action.Code = "DOWNLOAD_DIR_INVALID"
	// CodeUploadFailed: the files could not be copied for the page (disk
	// full, permissions).
	CodeUploadFailed action.Code = "UPLOAD_FAILED"
	// CodeTimeout: the call ran out of time.
	CodeTimeout action.Code = "TIMEOUT"
	// CodeCanceled: the call was canceled before it finished.
	CodeCanceled action.Code = "CANCELED"
)

// Codes lists the codes above, for documentation and tests.
var Codes = []action.Code{
	CodeInvalidArgs, CodeTabNotFound, CodeTabSwitched, CodeTabCloseFailed, CodeDialogPending, CodeNoDialog,
	CodeDialogKindMismatch, CodeFedCMChooseAccount, CodeFedCMAccountNotFound, CodeSecretRefused,
	CodeUploadPathNotAllowed, CodeUploadNotFound, CodeUploadNotAFile, CodeUploadTooMany,
	CodeUploadTooLarge, CodeUploadNoChooser, CodeUploadUnsupportedPicker, CodeElementNotFound,
	CodeDownloadNotFound, CodeDownloadTimeout, CodeDownloadsOff, CodeDownloadDirInvalid, CodeUploadFailed,
	CodeTimeout, CodeCanceled,
}

// agentErr makes err fit for an agent: errors that already carry a code
// pass through, the end of a context becomes TIMEOUT or CANCELED, and
// anything else is wrapped with code, the message what and hint.
func agentErr(err error, code action.Code, what, hint string) error {
	if err == nil || action.CodeOf(err) != "" {
		return err
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return action.Wrap(err, CodeTimeout, what+" ran out of time", "Retry, with a longer timeout if the call takes one.")
	case errors.Is(err, context.Canceled):
		return action.Wrap(err, CodeCanceled, what+" was canceled", "Retry the call.")
	}
	return action.Wrap(err, code, what+": "+err.Error(), hint)
}

// ctxErr reports the end of ctx while waiting for what.
func ctxErr(ctx context.Context, what string) error {
	return agentErr(ctx.Err(), CodeTimeout, what, "")
}
