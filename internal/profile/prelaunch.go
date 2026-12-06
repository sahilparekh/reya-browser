package profile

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
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/osperm"
	"github.com/sahilparekh/reya-browser/internal/proc"
)

// ClearStaleSingleton removes the browser's Singleton* lock files from userData when they are
// stale: the owning pid is dead, or now runs a program that is not a browser on this directory,
// or (when holdsLock, the caller holding the profile's own lock) the lock names another host
// (a copied or imported profile). A live browser on this directory means PROFILE_IN_USE, naming
// its pid. Lock files are unlinked, never followed. Without this, a browser that was killed
// leaves a lock that makes the next launch hang.
func ClearStaleSingleton(userData string, holdsLock bool) (proc.LockResult, error) {
	if err := plainDir(userData); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return proc.LockResult{Status: proc.LockAbsent}, nil
		}
		return proc.LockResult{}, err
	}
	res, err := proc.ClearStaleLocks(userData, proc.LockOptions{AllowOtherHost: holdsLock})
	if err != nil {
		return res, ioErr(err, "clear stale lock files in "+userData)
	}
	switch res.Status {
	case proc.LockHeld:
		who := fmt.Sprintf(" (pid %d)", res.Owner.PID)
		if res.Owner.PID == 0 {
			who = "" // Windows names no owner
		}
		return res, action.New(CodeInUse,
			fmt.Sprintf("the profile directory %s is open in another browser%s", userData, who),
			"Close that browser window, or ask a human to run 'reya-browser profile kill <name>' if it is stuck.")
	case proc.LockedByOtherHost:
		return res, action.New(CodeInUse,
			fmt.Sprintf("the profile directory %s is locked by a browser on host %q", userData, res.Owner.Host),
			"Close the browser on that host first; the profile directory may be shared or synced.")
	}
	return res, nil
}

// prefsPath is the browser's per-profile preferences file.
func prefsPath(userData string) string { return filepath.Join(userData, "Default", "Preferences") }

// SanitizePrefs prepares the preferences of a profile for a clean launch: the last exit counts
// as normal (no "restore pages?" bubble and no restored tabs after a kill), startup opens a new
// tab page instead of restoring the last session, and the password manager does not offer to
// save passwords (its bubble covers page elements). Autofill and autocomplete are off too: the
// browser would otherwise keep what was typed into a submitted form's text fields (a secret
// typed into a field such as an API key box among them) in the profile, and offer it back in
// another page's field, where no guard follows it. Unknown keys are kept. A corrupt file is
// renamed to Preferences.corrupt-<time> and replaced.
func SanitizePrefs(userData string) error {
	return editPrefs(userData, func(p map[string]any) {
		setPref(p, "profile.exit_type", "Normal")
		setPref(p, "profile.exited_cleanly", true)
		setPref(p, "session.restore_on_startup", 5)
		setPref(p, "session.startup_urls", []any{})
		setPref(p, "credentials_enable_service", false)
		setPref(p, "profile.password_manager_enabled", false)
		autofillOff(p)
	})
}

// DisableAutofill turns the browser's autofill and autocomplete off in a profile, as
// SanitizePrefs does; throwaway profiles get only this.
func DisableAutofill(userData string) error {
	return editPrefs(userData, autofillOff)
}

func autofillOff(p map[string]any) {
	setPref(p, "autofill.profile_enabled", false)
	setPref(p, "autofill.credit_card_enabled", false)
}

// WriteDownloadPrefs makes the browser save downloads to dir without asking. The browser reads
// preferences only at launch; the tab layer still sets the download behavior after attaching.
// PDF handling is not touched: changing it is visible to pages.
func WriteDownloadPrefs(userData, dir string) error {
	if !filepath.IsAbs(dir) {
		return action.New(CodeOptionInvalid, fmt.Sprintf("download directory %q is not an absolute path", dir),
			"Give an absolute path.")
	}
	dir = filepath.Clean(dir)
	return editPrefs(userData, func(p map[string]any) {
		setPref(p, "download.default_directory", dir)
		setPref(p, "download.prompt_for_download", false)
		setPref(p, "download.directory_upgrade", true)
		setPref(p, "download.extensions_to_open", "")
		setPref(p, "savefile.default_directory", dir)
	})
}

// editPrefs reads, edits and atomically rewrites Default/Preferences, creating it if missing.
func editPrefs(userData string, edit func(map[string]any)) error {
	if err := plainDir(userData); err != nil {
		return err
	}
	if err := ensurePlainDir(filepath.Join(userData, "Default")); err != nil {
		return err
	}
	path := prefsPath(userData)
	prefs, err := readPrefs(path)
	if err != nil {
		return err
	}
	edit(prefs)
	raw, err := json.Marshal(prefs)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, raw)
}

// ErrPrefKey marks a preference key with an empty part ("a..b").
var ErrPrefKey = errors.New("preference key has an empty part")

// MergePrefs merges prefs (dotted keys such as "intl.accept_languages") into the profile's
// Default/Preferences in userData, creating the file if missing. Other keys are kept and
// numbers keep their exact text. Unlike the pre-launch cleanup it never discards anything: a file
// that is not a JSON object, or a key whose path runs through a value that is not an object, is
// an error and the file is left as it was (run Prepare or SanitizePrefs first, which set a corrupt
// file aside). A key with an empty part wraps ErrPrefKey. The browser must not be running on the
// profile.
func MergePrefs(userData string, prefs map[string]any) error {
	return mergePrefs(userData, prefs, nil)
}

// ApplyOwnedPrefs is MergePrefs for preferences Reya Browser owns. For every key it writes, the
// file record (beside the profile, 0600) keeps the value written and the value the key held
// before (or that it was absent). A key an earlier call wrote that prefs no longer holds is put
// back to its earlier value, but only while the preferences still hold the value written then: a
// value changed since (by the user, in the browser) is left alone and forgotten. A key that
// already holds the wanted value is the user's own and is not recorded, so it is never taken
// away. A record that cannot be read is an error and nothing is changed.
func ApplyOwnedPrefs(userData, record string, prefs map[string]any) error {
	rec, err := readOwnedRecord(record)
	if err != nil {
		return err
	}
	next := ownedRecord{Version: ownedRecordVersion, Keys: map[string]ownedKey{}}
	err = mergePrefs(userData, prefs, func(cur map[string]any) error {
		for k, want := range prefs {
			have, present := lookupPref(cur, k)
			old, owned := rec.Keys[k]
			switch {
			case owned && present && jsonEqual(have, old.Value):
				// Still the value written: keep the value from before.
				old.Value = want
				next.Keys[k] = old
			case present && jsonEqual(have, want):
				// The user's own setting (or one changed to ours since): not ours to take away.
			default:
				next.Keys[k] = ownedKey{Value: want, Prev: have, Absent: !present}
			}
		}
		for k, old := range rec.Keys {
			if _, still := prefs[k]; still {
				continue
			}
			have, present := lookupPref(cur, k)
			if !present || !jsonEqual(have, old.Value) {
				continue // changed since: the user's now
			}
			if old.Absent {
				removePref(cur, k, old.Value)
			} else if err := mergePref(cur, k, old.Prev); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(next.Keys) == 0 {
		if err := os.Remove(record); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return ioErr(err, "remove "+record)
		}
		return nil
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return ioErr(err, "encode "+record)
	}
	return writeFileAtomic(record, raw)
}

// ownedRecordVersion is the version of the owned-preferences record.
const ownedRecordVersion = 1

// ownedRecord is the record of the preferences Reya Browser wrote.
type ownedRecord struct {
	Version int                 `json:"version"`
	Keys    map[string]ownedKey `json:"keys"`
}

// ownedKey is one preference written: the value written, and the one before (Absent: none).
type ownedKey struct {
	Value  any  `json:"value"`
	Prev   any  `json:"prev,omitempty"`
	Absent bool `json:"absent,omitempty"`
}

// readOwnedRecord reads the record; a missing file is an empty record, anything that is not a
// record (another format, wrong types, not a regular file) is an error.
func readOwnedRecord(path string) (ownedRecord, error) {
	raw, err := readPrefsStrict(path)
	if err != nil {
		return ownedRecord{}, err
	}
	rec := ownedRecord{Keys: map[string]ownedKey{}}
	if len(raw) == 0 {
		return rec, nil
	}
	bad := action.New(CodeIO, "cannot read "+path+": it is not a record of owned preferences",
		"Remove the file; preferences Reya Browser set earlier then stay as they are.")
	enc, err := json.Marshal(raw)
	if err != nil {
		return ownedRecord{}, bad
	}
	dec := json.NewDecoder(bytes.NewReader(enc))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if dec.Decode(&rec) != nil || rec.Version != ownedRecordVersion || rec.Keys == nil {
		return ownedRecord{}, bad
	}
	for k := range rec.Keys {
		for _, part := range splitDots(k) {
			if part == "" {
				return ownedRecord{}, bad
			}
		}
	}
	return rec, nil
}

// lookupPref returns a dotted key's value and whether it is set.
func lookupPref(p map[string]any, key string) (any, bool) {
	parts := splitDots(key)
	for _, k := range parts[:len(parts)-1] {
		next, ok := p[k].(map[string]any)
		if !ok {
			return nil, false
		}
		p = next
	}
	v, ok := p[parts[len(parts)-1]]
	return v, ok
}

// jsonEqual compares two values as JSON.
func jsonEqual(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(x) == string(y)
}

// mergePrefs sets prefs, then runs edit (if any) on the preferences, and writes them back.
func mergePrefs(userData string, prefs map[string]any, edit func(cur map[string]any) error) error {
	if len(prefs) == 0 && edit == nil {
		return nil
	}
	if !filepath.IsAbs(userData) {
		return action.New(CodeOptionInvalid, fmt.Sprintf("profile directory %q is not an absolute path", userData), "Give an absolute path.")
	}
	keys := make([]string, 0, len(prefs))
	for k := range prefs {
		for _, part := range splitDots(k) {
			if part == "" {
				return action.Wrap(ErrPrefKey, CodeOptionInvalid, fmt.Sprintf("preference key %q has an empty part", k), "")
			}
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if err := plainDir(userData); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ioErr(err, "use "+userData)
		}
		return err
	}
	if err := ensurePlainDir(filepath.Join(userData, "Default")); err != nil {
		return err
	}
	path := prefsPath(userData)
	cur, err := readPrefsStrict(path)
	if err != nil {
		return err
	}
	if edit != nil {
		// The edit sees the preferences before prefs is merged, to record what they held.
		if err := edit(cur); err != nil {
			return err
		}
	}
	for _, k := range keys {
		if err := mergePref(cur, k, prefs[k]); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(cur)
	if err != nil {
		return ioErr(err, "encode "+path)
	}
	return writeFileAtomic(path, raw)
}

// readPrefsStrict reads the preferences as a JSON object; a file that is not one is an error.
// It never follows a symlink and never waits on a FIFO or device in the file's place.
func readPrefsStrict(path string) (map[string]any, error) {
	notRegular := action.New(CodePathRefused, "refusing to use "+path+": it is not a regular file", "Remove it.")
	before, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, ioErr(err, "read "+path)
	}
	if !before.Mode().IsRegular() {
		return nil, notRegular
	}
	f, err := os.OpenFile(path, os.O_RDONLY|oNoFollow|oNonBlock, 0)
	if err != nil {
		return nil, ioErr(err, "read "+path)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, ioErr(err, "read "+path)
	}
	if !fi.Mode().IsRegular() || !os.SameFile(before, fi) {
		return nil, notRegular
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxPrefsBytes+1))
	if err != nil {
		return nil, ioErr(err, "read "+path)
	}
	var prefs map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if len(raw) > maxPrefsBytes || dec.Decode(&prefs) != nil || prefs == nil || dec.More() {
		return nil, action.New(CodeIO, "cannot merge into "+path+": it is not a JSON object",
			"Run the profile's pre-launch cleanup first, which sets a corrupt preferences file aside.")
	}
	return prefs, nil
}

// removePref deletes a dotted key when it holds want (compared as JSON).
func removePref(p map[string]any, key string, want any) {
	parts := splitDots(key)
	for _, k := range parts[:len(parts)-1] {
		next, ok := p[k].(map[string]any)
		if !ok {
			return
		}
		p = next
	}
	last := parts[len(parts)-1]
	cur, ok := p[last]
	if !ok {
		return
	}
	a, err1 := json.Marshal(cur)
	b, err2 := json.Marshal(want)
	if err1 == nil && err2 == nil && string(a) == string(b) {
		delete(p, last)
	}
}

// mergePref sets a dotted key, creating missing intermediate objects. It refuses to replace a
// value that is not an object on the way, which would drop browser settings.
func mergePref(p map[string]any, key string, v any) error {
	parts := splitDots(key)
	for _, k := range parts[:len(parts)-1] {
		switch next := p[k].(type) {
		case map[string]any:
			p = next
		case nil:
			m := map[string]any{}
			p[k] = m
			p = m
		default:
			return action.New(CodeIO, fmt.Sprintf("preference %q is not an object; cannot set %q", k, key),
				"The preferences file is unusual; reset it with the profile's pre-launch cleanup.")
		}
	}
	p[parts[len(parts)-1]] = v
	return nil
}

// maxPrefsBytes bounds the preferences file we are willing to rewrite.
const maxPrefsBytes = 32 << 20

// readPrefs reads the preferences as a JSON object. Numbers keep their exact text.
func readPrefs(path string) (map[string]any, error) {
	f, err := osperm.OpenFilePrivate(path, os.O_RDONLY) // never follows a final link (Windows too)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, ioErr(err, "read "+path)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, ioErr(err, "read "+path)
	}
	if !fi.Mode().IsRegular() {
		return nil, action.New(CodePathRefused, "refusing to use "+path+": it is not a regular file", "Remove it.")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxPrefsBytes+1))
	if err != nil {
		return nil, ioErr(err, "read "+path)
	}
	var prefs map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if len(raw) <= maxPrefsBytes && dec.Decode(&prefs) == nil && prefs != nil && !dec.More() {
		return prefs, nil
	}
	backup := fmt.Sprintf("%s.corrupt-%s", path, time.Now().UTC().Format("20060102T150405.000000000Z"))
	_ = f.Close() // Windows cannot rename a file that is open
	if err := os.Rename(path, backup); err != nil {
		return nil, ioErr(err, "set aside the corrupt "+path)
	}
	return map[string]any{}, nil
}

// setPref sets a dotted key, creating (or replacing non-object) intermediate objects.
func setPref(p map[string]any, key string, v any) {
	parts := splitDots(key)
	for _, k := range parts[:len(parts)-1] {
		next, ok := p[k].(map[string]any)
		if !ok {
			next = map[string]any{}
			p[k] = next
		}
		p = next
	}
	p[parts[len(parts)-1]] = v
}

func splitDots(key string) []string {
	var out []string
	start := 0
	for i := 0; i < len(key); i++ {
		if key[i] == '.' {
			out = append(out, key[start:i])
			start = i + 1
		}
	}
	return append(out, key[start:])
}

// PrepareOptions configures Prepare.
type PrepareOptions struct {
	// DownloadDir, when set, is written as the download directory.
	DownloadDir string
	// Session is used in the profile.locks_cleared event.
	Session string
}

// PrepareResult reports what Prepare did.
type PrepareResult struct {
	// LocksCleared lists the stale lock files that were removed.
	LocksCleared []string `json:"locks_cleared,omitempty"`
}

// Prepare readies the bound profile for a launch: stale browser lock files are cleared (a live
// browser on the profile is PROFILE_IN_USE), the preferences are sanitized, and the download
// directory is written if given.
func (b *Binding) Prepare(o PrepareOptions) (PrepareResult, error) {
	var res PrepareResult
	ud := b.UserDataDir()
	if err := ensurePlainDir(ud); err != nil {
		return res, err
	}
	lr, err := ClearStaleSingleton(ud, true)
	if err != nil {
		return res, err
	}
	if len(lr.Removed) > 0 {
		res.LocksCleared = lr.Removed
		b.s.publish(o.Session, EventLocksCleared, map[string]any{"profile": b.name, "removed": lr.Removed})
	}
	if err := SanitizePrefs(ud); err != nil {
		return res, err
	}
	if o.DownloadDir != "" {
		if err := WriteDownloadPrefs(ud, o.DownloadDir); err != nil {
			return res, err
		}
	}
	return res, nil
}
