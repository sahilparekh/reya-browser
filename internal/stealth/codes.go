package stealth

import "github.com/sahilparekh/reya-browser/internal/action"

// Error codes returned by this package. They are carried in *action.Error.
const (
	// CodePersonaInvalid: a persona (or persona.json) is malformed, written by
	// a newer version, or internally inconsistent.
	CodePersonaInvalid action.Code = "PERSONA_INVALID"
	// CodePersonaIO: reading or writing persona.json failed.
	CodePersonaIO action.Code = "PERSONA_IO"
	// CodePersonaHostMismatch: the persona was made on another operating
	// system. Applying it would make the browser claim an OS it does not run
	// on, which is refused.
	CodePersonaHostMismatch action.Code = "PERSONA_HOST_MISMATCH"
	// CodeHostUnsupported: the host runs an operating system personas are not
	// made for (anything but macOS, Linux and Windows). It is refused rather
	// than reported as another OS.
	CodeHostUnsupported action.Code = "HOST_UNSUPPORTED"
	// CodeGeoInvalid: a supplied location (time zone, locale, country,
	// coordinates) is not valid.
	CodeGeoInvalid action.Code = "GEO_INVALID"
	// CodeBrowserInfoInvalid: the browser version or brand given to build the
	// user agent is unusable.
	CodeBrowserInfoInvalid action.Code = "BROWSER_INFO_INVALID"
)
