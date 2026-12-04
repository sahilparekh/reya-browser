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
	"time"

	"github.com/reya-ai/reya-browser/internal/action"
	"github.com/reya-ai/reya-browser/internal/proc"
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
		return res, action.New(CodeInUse,
			fmt.Sprintf("the profile directory %s is open in another browser (pid %d)", userData, res.Owner.PID),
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
// save passwords (its bubble covers page elements). Unknown keys are kept. A corrupt file is
// renamed to Preferences.corrupt-<time> and replaced.
func SanitizePrefs(userData string) error {
	return editPrefs(userData, func(p map[string]any) {
		setPref(p, "profile.exit_type", "Normal")
		setPref(p, "profile.exited_cleanly", true)
		setPref(p, "session.restore_on_startup", 5)
		setPref(p, "session.startup_urls", []any{})
		setPref(p, "credentials_enable_service", false)
		setPref(p, "profile.password_manager_enabled", false)
	})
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

// maxPrefsBytes bounds the preferences file we are willing to rewrite.
const maxPrefsBytes = 32 << 20

// readPrefs reads the preferences as a JSON object. Numbers keep their exact text.
func readPrefs(path string) (map[string]any, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|oNoFollow, 0)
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
