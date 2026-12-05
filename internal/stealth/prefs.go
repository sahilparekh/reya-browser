package stealth

import (
	"errors"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/profile"
)

// WritePrefs merges prefs (dotted keys, as in Launch.Prefs) into the
// profile's Default/Preferences, creating it if missing. Other keys are kept
// and numbers keep their exact text. A file that is not a JSON object is an
// error and is left alone (the profile store's pre-launch cleanup sets
// corrupt files aside first). The browser must not be running on the profile.
//
// It is profile.MergePrefs with this package's error codes: a key with an
// empty part is CodePersonaInvalid, anything else CodePersonaIO.
func WritePrefs(userDataDir string, prefs map[string]any) error {
	err := profile.MergePrefs(userDataDir, prefs)
	if err == nil {
		return nil
	}
	msg, hint := err.Error(), ""
	var ae *action.Error
	if errors.As(err, &ae) {
		msg, hint = ae.Message, ae.Hint
	}
	if errors.Is(err, profile.ErrPrefKey) {
		return action.Wrap(err, CodePersonaInvalid, msg, hint)
	}
	return action.Wrap(err, CodePersonaIO, msg, hint)
}
