package stealth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/reya-ai/reya-browser/internal/action"
)

// maxPrefsBytes bounds the preferences file WritePrefs rewrites.
const maxPrefsBytes = 32 << 20

// WritePrefs merges prefs (dotted keys, as in Launch.Prefs) into the
// profile's Default/Preferences, creating it if missing. Other keys are kept
// and numbers keep their exact text. A file that is not a JSON object is an
// error and is left alone (the profile store's pre-launch cleanup sets
// corrupt files aside first). The browser must not be running on the profile.
func WritePrefs(userDataDir string, prefs map[string]any) error {
	if len(prefs) == 0 {
		return nil
	}
	if err := plainDir(userDataDir); err != nil {
		return err
	}
	def := filepath.Join(userDataDir, "Default")
	if err := os.Mkdir(def, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return ioErr(err, "create "+def)
	}
	if err := plainDir(def); err != nil {
		return err
	}
	path := filepath.Join(def, "Preferences")
	cur, err := readPrefs(path)
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(prefs))
	for k := range prefs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if err := setPref(cur, k, prefs[k]); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(cur)
	if err != nil {
		return ioErr(err, "encode "+path)
	}
	return writeFileAtomic(path, raw)
}

func readPrefs(path string) (map[string]any, error) {
	f, err := openRegular(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]any{}, nil
	}
	if errors.Is(err, errNotRegular) {
		return nil, action.New(CodePersonaIO, "refusing to use "+path+": it is not a regular file", "Remove it.")
	}
	if err != nil {
		return nil, ioErr(err, "read "+path)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxPrefsBytes+1))
	if err != nil {
		return nil, ioErr(err, "read "+path)
	}
	var prefs map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if len(raw) > maxPrefsBytes || dec.Decode(&prefs) != nil || prefs == nil || dec.More() {
		return nil, action.New(CodePersonaIO, "cannot merge into "+path+": it is not a JSON object",
			"Run the profile's pre-launch cleanup first, which sets a corrupt preferences file aside.")
	}
	return prefs, nil
}

// setPref sets a dotted key, creating intermediate objects. It refuses to
// replace a non-object value on the way, which would drop browser settings.
func setPref(p map[string]any, key string, v any) error {
	parts := strings.Split(key, ".")
	for _, k := range parts {
		if k == "" {
			return action.New(CodePersonaInvalid, fmt.Sprintf("preference key %q has an empty part", key), "")
		}
	}
	for _, k := range parts[:len(parts)-1] {
		switch next := p[k].(type) {
		case map[string]any:
			p = next
		case nil:
			m := map[string]any{}
			p[k] = m
			p = m
		default:
			return action.New(CodePersonaIO, fmt.Sprintf("preference %q is not an object; cannot set %q", k, key),
				"The preferences file is unusual; reset it with the profile's pre-launch cleanup.")
		}
	}
	p[parts[len(parts)-1]] = v
	return nil
}
