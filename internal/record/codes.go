package record

import "github.com/sahilparekh/reya-browser/internal/action"

// Error codes owned by the recording. They are carried in *action.Error.
const (
	// CodeUnavailable: recording is turned off, or there is no recording of that session.
	CodeUnavailable action.Code = "RECORDING_UNAVAILABLE"
	// CodeNotActive: the session has no DOM recording (it is off for the session).
	CodeNotActive action.Code = "RECORDING_NOT_ACTIVE"
	// CodeLimit: the session's recording reached its size limit; later commands are not logged.
	CodeLimit action.Code = "RECORDING_LIMIT"
	// CodeTraceTooLarge: a trace export grew past record.export_max_mb.
	CodeTraceTooLarge action.Code = "TRACE_TOO_LARGE"
	// CodeExportPathDenied: an export path cannot be used (it exists, or its folder does not).
	CodeExportPathDenied action.Code = "EXPORT_PATH_DENIED"
	// CodeExportFailed: writing a trace failed.
	CodeExportFailed action.Code = "EXPORT_FAILED"
)
