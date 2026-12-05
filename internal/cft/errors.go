package cft

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
)

// Error codes. Download and checksum failures reuse the browser package's codes
// so agents see one vocabulary for "the browser could not be obtained".
const (
	// CodeDownloadFailed: the index or the archive could not be fetched or
	// failed verification.
	CodeDownloadFailed = browser.CodeDownloadFailed
	// CodeChecksumMismatch: the archive did not match the pinned sha256.
	CodeChecksumMismatch = browser.CodeChecksumMismatch
	// CodePlatformUnsupported: Chrome for Testing publishes no build for this
	// operating system and architecture (or not for the requested version).
	CodePlatformUnsupported action.Code = "BROWSER_PLATFORM_UNSUPPORTED"
	// CodeLibrariesMissing: the downloaded browser needs system libraries the
	// host does not have.
	CodeLibrariesMissing action.Code = "BROWSER_LIBRARIES_MISSING"
	// CodeCacheUnsafe: the cache directory is a symlink, is writable by other
	// users, or belongs to another user.
	CodeCacheUnsafe action.Code = "BROWSER_CACHE_UNSAFE"
	// CodeDownloadDisabled: no matching build is cached and downloading is off.
	CodeDownloadDisabled action.Code = "BROWSER_DOWNLOAD_DISABLED"
	// CodeVersionUnknown: the requested version does not exist in the index.
	CodeVersionUnknown action.Code = "BROWSER_VERSION_UNKNOWN"
	// CodeInstallInvalid: the unpacked build failed verification (executable
	// missing, wrong version, unsafe archive).
	CodeInstallInvalid action.Code = "BROWSER_INSTALL_INVALID"
)

// ErrDownloadDisabled is the cause carried by CodeDownloadDisabled errors.
var ErrDownloadDisabled = errors.New("downloading Chrome for Testing is disabled")

// distroHint is the advice when no official build fits the host.
const distroHint = "Install Chromium or Google Chrome from your distribution's packages (for example `apt install chromium` or `dnf install chromium`) and Reya Browser will find it, or name a browser binary in REYA_BROWSER_CHROME_PATH."

// windowsHint is the advice on Windows, where Chrome and Edge have native installers.
const windowsHint = "Install Google Chrome and Reya Browser will find it, or name a browser binary (for example Microsoft Edge's msedge.exe) in REYA_BROWSER_CHROME_PATH."

// UnsupportedPlatformError reports that no official build exists for the host
// platform, or that the requested version has none for it.
type UnsupportedPlatformError struct {
	GOOS, GOARCH string
	Platform     Platform // empty when the OS/arch has no platform key at all
	Version      string   // set when the platform exists but this version lacks it
}

func (e *UnsupportedPlatformError) Error() string {
	if e.Platform != "" && e.Version != "" {
		return fmt.Sprintf("Chrome for Testing %s has no %s build", e.Version, e.Platform)
	}
	return fmt.Sprintf("Chrome for Testing publishes no build for %s/%s", e.GOOS, e.GOARCH)
}

func unsupported(e *UnsupportedPlatformError) error {
	hint := distroHint
	switch {
	case e.Platform == PlatformLinuxARM64:
		hint = "Official linux-arm64 builds exist only for recent versions; ask for \"stable\" or a newer version, or " + lowerFirst(distroHint)
	case e.Platform.isWindows() || e.GOOS == "windows":
		hint = windowsHint
	}
	return action.Wrap(e, CodePlatformUnsupported, e.Error(), hint)
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

// MissingLibrariesError lists the shared libraries the browser needs that the
// host cannot provide.
type MissingLibrariesError struct {
	Binary    string
	Libraries []string // sonames (or the interpreter path) not found
}

func (e *MissingLibrariesError) Error() string {
	return fmt.Sprintf("%s needs shared libraries that are not installed: %s", e.Binary, strings.Join(e.Libraries, ", "))
}

func missingLibraries(e *MissingLibrariesError) error {
	return action.Wrap(e, CodeLibrariesMissing, e.Error(), librariesHint(e.Libraries))
}

// debianPackages maps common sonames Chrome links against to the Debian/Ubuntu
// package that ships them, only to make the hint concrete.
var debianPackages = map[string]string{
	"libnss3.so":             "libnss3",
	"libnssutil3.so":         "libnss3",
	"libsmime3.so":           "libnss3",
	"libnspr4.so":            "libnspr4",
	"libgbm.so.1":            "libgbm1",
	"libasound.so.2":         "libasound2",
	"libatk-1.0.so.0":        "libatk1.0-0",
	"libatk-bridge-2.0.so.0": "libatk-bridge2.0-0",
	"libatspi.so.0":          "libatspi2.0-0",
	"libcups.so.2":           "libcups2",
	"libdrm.so.2":            "libdrm2",
	"libxkbcommon.so.0":      "libxkbcommon0",
	"libXcomposite.so.1":     "libxcomposite1",
	"libXdamage.so.1":        "libxdamage1",
	"libXfixes.so.3":         "libxfixes3",
	"libXrandr.so.2":         "libxrandr2",
	"libX11.so.6":            "libx11-6",
	"libXext.so.6":           "libxext6",
	"libxcb.so.1":            "libxcb1",
	"libpango-1.0.so.0":      "libpango-1.0-0",
	"libcairo.so.2":          "libcairo2",
	"libdbus-1.so.3":         "libdbus-1-3",
	"libexpat.so.1":          "libexpat1",
	"libglib-2.0.so.0":       "libglib2.0-0",
	"libgobject-2.0.so.0":    "libglib2.0-0",
	"libgio-2.0.so.0":        "libglib2.0-0",
	"libudev.so.1":           "libudev1",
}

func librariesHint(libs []string) string {
	pk := map[string]bool{}
	for _, l := range libs {
		if p, ok := debianPackages[l]; ok {
			pk[p] = true
		}
	}
	hint := "Install them with your distribution's package manager"
	if len(pk) > 0 {
		names := make([]string, 0, len(pk))
		for p := range pk {
			names = append(names, p)
		}
		sort.Strings(names)
		hint += " (on Debian/Ubuntu: apt install " + strings.Join(names, " ") + ")"
	}
	return hint + ", or install Chromium or Google Chrome from your distribution, which brings them in. Reya Browser never installs system packages itself."
}

// UnsafeCacheError says why the cache directory was refused.
type UnsafeCacheError struct {
	Dir    string
	Reason string
}

func (e *UnsafeCacheError) Error() string {
	return fmt.Sprintf("cache directory %s is unsafe: %s", e.Dir, e.Reason)
}

func unsafeCache(dir, reason string) error {
	e := &UnsafeCacheError{Dir: dir, Reason: reason}
	return action.Wrap(e, CodeCacheUnsafe, e.Error(),
		"Use a directory owned by you with mode 0700 (chmod 700 <dir>), not a symlink.")
}

func downloadFailed(cause error, format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	if cause != nil {
		msg += ": " + cause.Error()
	}
	return action.Wrap(cause, CodeDownloadFailed, msg,
		"Retry; an interrupted download resumes where it stopped. Or install Google Chrome, or set REYA_BROWSER_CHROME_PATH to a Chrome or Chromium binary.")
}

func installInvalid(cause error, format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	if cause != nil {
		msg += ": " + cause.Error()
	}
	return action.Wrap(cause, CodeInstallInvalid, msg,
		"The archive was discarded. Retry; if it keeps failing, install Google Chrome or set REYA_BROWSER_CHROME_PATH to a Chrome or Chromium binary.")
}
