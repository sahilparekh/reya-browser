package proc

import "github.com/sahilparekh/reya-browser/internal/action"

// Error codes returned by this package. They are carried in *action.Error.
const (
	// CodeForeignDir means a kill was refused because the user-data-dir is not under one of the
	// configured data roots (and KillOptions.AllowForeign was not set).
	CodeForeignDir action.Code = "PROC_FOREIGN_DIR"
	// CodeBadDir means the user-data-dir argument is empty or not an absolute path.
	CodeBadDir action.Code = "PROC_BAD_DIR"
	// CodeListFailed means the process table could not be read.
	CodeListFailed action.Code = "PROC_LIST_FAILED"
	// CodeInexactListing means some processes of the profile were found only through a joined
	// command line (no exact argv), so they were reported but not signalled.
	CodeInexactListing action.Code = "PROC_INEXACT_LISTING"
	// CodeUnsupported means process inspection is not implemented on this operating system.
	CodeUnsupported action.Code = "PROC_UNSUPPORTED"
)
