package profile

import "github.com/sahilparekh/reya-browser/internal/action"

// Error codes returned by this package. They are carried in *action.Error.
const (
	// CodeNotFound: no profile has this name.
	CodeNotFound action.Code = "PROFILE_NOT_FOUND"
	// CodeExists: a profile with this name already exists.
	CodeExists action.Code = "PROFILE_EXISTS"
	// CodeNameInvalid: the name does not match the allowed pattern, or is reserved.
	CodeNameInvalid action.Code = "PROFILE_NAME_INVALID"
	// CodeInUse: the profile is bound to a live session (ours, another daemon's, or a browser
	// started outside Reya Browser).
	CodeInUse action.Code = "PROFILE_IN_USE"
	// CodeVersionDowngrade: the browser is older than the one that last opened the profile.
	CodeVersionDowngrade action.Code = "PROFILE_VERSION_DOWNGRADE"
	// CodeEngineMismatch: the profile was created for another engine.
	CodeEngineMismatch action.Code = "PROFILE_ENGINE_MISMATCH"
	// CodeConfirmRequired: a destructive operation was asked for without confirmation.
	CodeConfirmRequired action.Code = "PROFILE_CONFIRM_REQUIRED"
	// CodePathRefused: a path is a symlink, not a plain directory, or lies outside the
	// directories Reya Browser manages.
	CodePathRefused action.Code = "PROFILE_PATH_REFUSED"
	// CodeMetadataInvalid: profile.json cannot be read or is from a newer version.
	CodeMetadataInvalid action.Code = "PROFILE_METADATA_INVALID"
	// CodeOptionInvalid: an option (engine, keychain mode, fingerprint choice) has an unknown value.
	CodeOptionInvalid action.Code = "PROFILE_OPTION_INVALID"
	// CodeIO: a file system operation on the profile failed.
	CodeIO action.Code = "PROFILE_IO"
	// CodeForceCloseIncomplete: a force close could not confirm every process gone.
	CodeForceCloseIncomplete action.Code = "FORCE_CLOSE_INCOMPLETE"
)
