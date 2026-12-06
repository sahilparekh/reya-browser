package tabs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/winpath"
)

// Upload limits used when UploadPolicy leaves them zero.
const (
	DefaultUploadMaxBytes = 512 << 20
	DefaultUploadMaxFiles = 20
	// InlineMaxBytes caps the files of one upload given by content.
	InlineMaxBytes = 25 << 20
)

// UploadPolicy decides which local files a page may receive. The point is
// that text on a page ("upload ~/.ssh/id_rsa") cannot get a file sent: only
// files inside an upload root are allowed, and some places are refused even
// inside a root.
type UploadPolicy struct {
	// Roots are directories files may come from, set by a person (config or
	// command line), never by an agent. The staging and download
	// directories are roots too. A root that is / or the home folder itself
	// is ignored: it would let every file of the person through.
	Roots []string
	// StagingDir is where files given inline, and the copies the browser
	// reads, are written. It is a root.
	StagingDir string
	// DownloadDir is the session's download directory, so a downloaded file
	// can be uploaded again. It is a root (Guard may still refuse its files).
	DownloadDir string
	// DataDir is the application's data directory. Nothing inside it is
	// allowed except StagingDir and DownloadDir, wherever those are.
	DataDir string
	// DownloadsRoot is the folder every session's download folder is made
	// in. Nothing inside it is allowed except DownloadDir: another session's
	// downloads are not this session's to send.
	DownloadsRoot string
	// Refused are folders of the application whose files are never sent,
	// even inside a root: its logs, settings, cache and run-time files, and
	// what else it writes outside the data directory.
	Refused []string
	// Guard, if set, is asked about every file that passed the rules above,
	// by its real path; an error refuses it.
	Guard func(real string) error
	// Home is the user's home directory, for the folders of the home that
	// are refused (other programs' settings, keys and credentials). Empty
	// means os.UserHomeDir.
	Home string
	// AllowHidden allows path elements below a root that start with a dot
	// (.ssh, .env, .git …).
	AllowHidden bool
	// MaxBytes caps the total size of one upload. Zero means
	// DefaultUploadMaxBytes.
	MaxBytes int64
	// MaxFiles caps the number of files in one upload. Zero means
	// DefaultUploadMaxFiles.
	MaxFiles int
}

func (p UploadPolicy) maxBytes() int64 {
	if p.MaxBytes <= 0 {
		return DefaultUploadMaxBytes
	}
	return p.MaxBytes
}

func (p UploadPolicy) maxFiles() int {
	if p.MaxFiles <= 0 {
		return DefaultUploadMaxFiles
	}
	return p.MaxFiles
}

func (p UploadPolicy) home() string {
	if p.Home != "" {
		return p.Home
	}
	h, _ := os.UserHomeDir()
	return h
}

// roots returns every usable root, staging and downloads first. / and the
// home folder itself are left out.
func (p UploadPolicy) roots() []string {
	home := p.home()
	var hfi os.FileInfo
	if home != "" {
		hfi, _ = os.Stat(home)
	}
	var out []string
	for _, r := range append([]string{p.StagingDir, p.DownloadDir}, p.Roots...) {
		if r == "" {
			continue
		}
		if real, err := filepath.EvalSymlinks(filepath.Clean(r)); err == nil {
			r = real
		}
		if r == "/" || r == filepath.VolumeName(r)+string(filepath.Separator) {
			continue
		}
		if fi, err := os.Stat(r); err == nil && hfi != nil && os.SameFile(fi, hfi) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// alwaysDenied are refused even inside a root.
var alwaysDenied = systemDenied()

// homeDenied lists folders of the home (relative to it) whose files are
// refused unless the root itself lies inside the folder: other programs'
// settings, browser profiles, keys and credentials.
func homeDenied() []string {
	list := []string{".ssh", ".gnupg", ".aws", ".azure", ".config", ".local/share", ".kube", ".docker",
		".password-store", ".mozilla", ".pki", ".gcloud", ".cache", ".thunderbird", ".var"}
	switch runtime.GOOS {
	case "darwin":
		list = append(list, "Library")
	case "windows":
		// Roaming and local application data: browser profiles, credentials, keys.
		list = append(list, "AppData")
	}
	return list
}

// CheckedFile is a file that passed the policy.
type CheckedFile struct {
	// Path is the file's real path (symlinks resolved).
	Path string
	// Name is its base name.
	Name string
	Size int64
}

// Check returns the real path of one file if the policy allows it. A file
// is allowed when its real path is a regular, non-hidden file inside a root,
// outside the refused folders, with no other name (hard link), and not
// larger than the size limit. A path outside every root is refused the same
// way whether or not it exists. Check reads metadata only; the file is
// opened (without following a final link) to compare it with what was
// checked, then closed. The upload itself gives the browser a copy (see
// Tracker.Upload), so a path changed after the check cannot matter.
func (p UploadPolicy) Check(path string) (CheckedFile, error) {
	f, cf, err := p.open(path)
	if err != nil {
		return CheckedFile{}, err
	}
	f.Close()
	return cf, nil
}

// open checks path like Check and returns the file open for reading.
func (p UploadPolicy) open(path string) (*os.File, CheckedFile, error) {
	notAllowed := func(why string) error {
		return action.New(CodeUploadPathNotAllowed, path+" "+why, p.hint())
	}
	if path == "" || !filepath.IsAbs(path) {
		return nil, CheckedFile{}, action.New(CodeUploadPathNotAllowed,
			fmt.Sprintf("%q is not an absolute path", path), p.hint())
	}
	clean := filepath.Clean(path)
	// On Windows, nothing is touched before the path is known to be a plain local path inside a
	// root: resolving a UNC or device path would already connect to the host or device it names.
	if err := winpath.Guard(path); err != nil {
		return nil, CheckedFile{}, notAllowed("is not a plain local path (network shares and devices are refused)")
	}
	if lexicalRootCheck && !p.lexicallyInRoot(clean) {
		return nil, CheckedFile{}, notAllowed("is not inside an upload root")
	}
	real, err := filepath.EvalSymlinks(clean)
	if err != nil {
		// Say only "not found" for a place files may come from.
		if parent, perr := realParent(clean); perr == nil {
			if _, _, ok := p.allowedPlace(parent); ok {
				return nil, CheckedFile{}, action.New(CodeUploadNotFound, clean+" does not exist or cannot be read",
					"Check the path; it must name an existing file.")
			}
		}
		return nil, CheckedFile{}, notAllowed("is not inside an upload root")
	}
	root, why, ok := p.allowedPlace(real)
	if !ok {
		return nil, CheckedFile{}, notAllowed(why)
	}
	if p.Guard != nil {
		if err := p.Guard(real); err != nil {
			return nil, CheckedFile{}, err
		}
	}
	fi, err := os.Lstat(real)
	if err != nil {
		return nil, CheckedFile{}, action.New(CodeUploadNotFound, clean+" cannot be read", "Check the path.")
	}
	if !fi.Mode().IsRegular() {
		return nil, CheckedFile{}, action.New(CodeUploadNotAFile, clean+" is not a regular file",
			"Give the path of a file, not a directory or device.")
	}
	f, err := os.OpenFile(real, openUploadFlags, 0)
	if err != nil {
		return nil, CheckedFile{}, action.Wrap(err, CodeUploadPathNotAllowed, clean+" cannot be opened", p.hint())
	}
	ffi, err := f.Stat()
	if err != nil || !ffi.Mode().IsRegular() || !os.SameFile(ffi, fi) {
		f.Close()
		return nil, CheckedFile{}, notAllowed("changed while it was checked")
	}
	if links(f, ffi) > 1 {
		f.Close()
		return nil, CheckedFile{}, notAllowed("has other names (hard links); copy it into " + root + " instead")
	}
	// The path must still lead to the file that was opened.
	if again, err := filepath.EvalSymlinks(clean); err != nil || again != real {
		f.Close()
		return nil, CheckedFile{}, notAllowed("changed while it was checked")
	}
	if ffi.Size() > p.maxBytes() {
		f.Close()
		return nil, CheckedFile{}, action.New(CodeUploadTooLarge,
			fmt.Sprintf("%s is %d bytes; the limit is %d", clean, ffi.Size(), p.maxBytes()),
			"Upload a smaller file, or ask the user to raise the upload size limit.")
	}
	return f, CheckedFile{Path: real, Name: filepath.Base(real), Size: ffi.Size()}, nil
}

// lexicalRootCheck makes open require a path spelled inside a root before it resolves anything.
// It is on for Windows, where resolving a path can reach the network; elsewhere a path may reach
// a root through a link (/tmp and /private/tmp on macOS), and the checks after resolving decide.
var lexicalRootCheck = runtime.GOOS == "windows"

// lexicallyInRoot reports whether clean is spelled inside one of the roots, as configured or as
// resolved, comparing whole elements without letter case (Windows paths ignore it). It touches
// only the roots, which come from the operator.
func (p UploadPolicy) lexicallyInRoot(clean string) bool {
	in := func(path, root string) bool {
		root = filepath.Clean(root)
		if !filepath.IsAbs(root) {
			return false
		}
		rel, err := filepath.Rel(strings.ToLower(root), strings.ToLower(path))
		return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) &&
			!filepath.IsAbs(rel)
	}
	for _, r := range append([]string{p.StagingDir, p.DownloadDir}, p.Roots...) {
		if r != "" && in(clean, r) {
			return true
		}
	}
	for _, r := range p.roots() {
		if in(clean, r) {
			return true
		}
	}
	return false
}

// realParent resolves the deepest existing folder above path.
func realParent(path string) (string, error) {
	dir := path
	for range 256 {
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(real, "x"), nil // a name inside it
		}
	}
	return "", errOutside
}

// allowedPlace reports whether the real path is in a place files may come
// from, with its root; if not, why.
func (p UploadPolicy) allowedPlace(real string) (string, string, bool) {
	for _, d := range alwaysDenied {
		if within(real, d) {
			return "", "is in a system folder (" + d + ")", false
		}
	}
	root, below, ok := p.rootOf(real)
	if !ok {
		return "", "is not inside an upload root", false
	}
	if home := p.home(); home != "" {
		if runtime.GOOS == "darwin" && within(real, filepath.Join(home, "Library", "Keychains")) {
			return "", "is in the keychain folder", false
		}
		for _, d := range homeDenied() {
			dir := filepath.Join(home, d)
			if within(real, dir) && !within(root, dir) {
				return "", "is in " + dir + ", where other programs keep settings and credentials", false
			}
		}
	}
	// Inside the data folder (profiles, the vault, recordings, exports, other sessions' files),
	// the downloads folder and the application's other folders, only this session's own upload
	// and download folders are places files may come from: by those folders' paths, not by how
	// the data folder is laid out.
	own := (p.StagingDir != "" && within(real, p.StagingDir)) || (p.DownloadDir != "" && within(real, p.DownloadDir))
	if !own {
		if p.DataDir != "" && within(real, p.DataDir) {
			return "", "is in the application's data folder", false
		}
		if p.DownloadsRoot != "" && within(real, p.DownloadsRoot) {
			return "", "is in another session's download folder", false
		}
		for _, d := range p.Refused {
			if d != "" && within(real, d) {
				return "", "is in a folder of the application's own (" + d + ")", false
			}
		}
	}
	if !p.AllowHidden {
		for _, part := range below {
			if strings.HasPrefix(part, ".") {
				return "", fmt.Sprintf("is inside a hidden folder or is a hidden file (%s, under %s)", part, root), false
			}
		}
	}
	return root, "", true
}

// CheckAll checks every path, the file count and the total size. Nothing
// is sent anywhere; the first refusal is returned.
func (p UploadPolicy) CheckAll(paths []string) ([]CheckedFile, error) {
	if len(paths) == 0 {
		return nil, action.New(CodeInvalidArgs, "no files to upload", "Pass paths (absolute file paths).")
	}
	if len(paths) > p.maxFiles() {
		return nil, action.New(CodeUploadTooMany,
			fmt.Sprintf("%d files given; the limit is %d", len(paths), p.maxFiles()), "Upload fewer files at once.")
	}
	out := make([]CheckedFile, 0, len(paths))
	var total int64
	for _, path := range paths {
		f, err := p.Check(path)
		if err != nil {
			return nil, err
		}
		total += f.Size
		if total > p.maxBytes() {
			return nil, action.New(CodeUploadTooLarge,
				fmt.Sprintf("the files add up to more than %d bytes", p.maxBytes()), "Upload fewer or smaller files.")
		}
		out = append(out, f)
	}
	return out, nil
}

func (p UploadPolicy) hint() string {
	roots := p.roots()
	if len(roots) == 0 {
		return "No upload folder is configured; ask the user to add an upload root."
	}
	h := "Allowed folders: " + strings.Join(roots, ", ") + "."
	if p.StagingDir != "" {
		h += " Copy the file into " + p.StagingDir + " if it should be uploaded, or ask the user to add a root."
	}
	return h
}

// rootOf returns the root that contains real and the path elements of real
// below it.
func (p UploadPolicy) rootOf(real string) (string, []string, bool) {
	for _, root := range p.roots() {
		rel, err := relTo(real, root)
		if err != nil || rel == "." {
			continue
		}
		return root, strings.Split(rel, string(filepath.Separator)), true
	}
	return "", nil, false
}

// Within reports whether the real path path is dir or inside it, by whole path elements, with
// dir resolved through links and folders compared by identity (see relTo).
func Within(path, dir string) bool { return dir != "" && within(path, dir) }

// within reports whether path is dir or inside it.
func within(path, dir string) bool {
	_, err := relTo(path, dir)
	return err == nil
}

var errOutside = errors.New("outside")

// relTo returns path relative to dir when path is dir or inside it, by
// whole path elements. dir is resolved through symlinks, and directories
// are compared by identity (os.SameFile), so differences in Unicode
// normalization or letter case that the file system ignores do not let a
// path slip out of, or into, a folder.
func relTo(path, dir string) (string, error) {
	rdir, err := filepath.EvalSymlinks(filepath.Clean(dir))
	if err != nil {
		rdir = filepath.Clean(dir)
	}
	if rel, err := filepath.Rel(rdir, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return rel, nil
	}
	dfi, err := os.Stat(rdir)
	if err != nil {
		return "", errOutside
	}
	var below []string
	cur := path
	for {
		if fi, err := os.Stat(cur); err == nil && os.SameFile(fi, dfi) {
			if len(below) == 0 {
				return ".", nil
			}
			for i, j := 0, len(below)-1; i < j; i, j = i+1, j-1 {
				below[i], below[j] = below[j], below[i]
			}
			return filepath.Join(below...), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", errOutside
		}
		below = append(below, filepath.Base(cur))
		cur = parent
	}
}
