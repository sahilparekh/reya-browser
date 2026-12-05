package cft

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/winpath"
)

// maxLinkTarget bounds a symlink entry's target length.
const maxLinkTarget = 4096

// maxLinkHops bounds symlink resolution while checking targets (the kernel's
// own limit is 32 or 40).
const maxLinkHops = 40

type entryKind int

const (
	kindDir entryKind = iota
	kindFile
	kindLink
)

type planned struct {
	f      *zip.File
	rel    string // clean, slash-separated, relative
	kind   entryKind
	perm   os.FileMode
	target string // symlink target
}

// archiveError marks a refused archive.
type archiveError struct{ msg string }

func (e *archiveError) Error() string { return "unsafe archive: " + e.msg }

func refuse(format string, args ...any) error {
	return &archiveError{msg: fmt.Sprintf(format, args...)}
}

// entryName validates a zip entry name and returns it cleaned. It refuses
// absolute paths, "..", "." and empty elements, backslashes (a separator on
// Windows and a smuggling trick elsewhere), NUL bytes and drive letters.
func entryName(name string) (string, error) {
	rel := strings.TrimSuffix(name, "/")
	switch {
	case rel == "":
		return "", refuse("empty entry name")
	case strings.ContainsAny(rel, "\\\x00"):
		return "", refuse("entry %q contains a backslash or NUL", name)
	case strings.HasPrefix(rel, "/"):
		return "", refuse("entry %q is an absolute path", name)
	case len(rel) >= 2 && rel[1] == ':':
		return "", refuse("entry %q has a drive letter", name)
	case path.Clean(rel) != rel:
		return "", refuse("entry %q is not a clean path", name)
	case !filepath.IsLocal(filepath.FromSlash(rel)):
		return "", refuse("entry %q leaves the destination", name)
	}
	for _, c := range strings.Split(rel, "/") {
		if c == "." || c == ".." {
			return "", refuse("entry %q leaves the destination", name)
		}
		if windowsNames {
			if why := windowsNameProblem(c); why != "" {
				return "", refuse("entry %q %s", name, why)
			}
		}
	}
	return rel, nil
}

// windowsNames applies the Windows file-name rules to entry names: on Windows a name the file
// system rewrites or reinterprets could alias another entry or a device.
var windowsNames = runtime.GOOS == "windows"

// windowsNameProblem says what is wrong with one path element on Windows, or "" (see
// winpath.NameProblem).
func windowsNameProblem(c string) string { return winpath.NameProblem(c) }

// planArchive checks the whole central directory before anything is written:
// entry count, names, kinds, sizes, duplicates, files under files or
// symlinks, data ranges inside the file and not overlapping (overlapping
// entries are a known zip-bomb construction), and symlink targets.
func planArchive(zr *zip.Reader, archiveSize int64, l Limits) ([]planned, error) {
	if len(zr.File) == 0 {
		return nil, refuse("archive is empty")
	}
	if len(zr.File) > l.MaxEntries {
		return nil, refuse("%d entries, more than the limit of %d", len(zr.File), l.MaxEntries)
	}
	type span struct{ start, end int64 }
	var spans []span
	var total uint64
	seen := map[string]entryKind{}
	plan := make([]planned, 0, len(zr.File))
	for _, f := range zr.File {
		rel, err := entryName(f.Name)
		if err != nil {
			return nil, err
		}
		if f.Flags&0x1 != 0 {
			return nil, refuse("entry %q is encrypted", f.Name)
		}
		if f.Method != zip.Store && f.Method != zip.Deflate {
			return nil, refuse("entry %q uses compression method %d", f.Name, f.Method)
		}
		mode := f.Mode()
		p := planned{f: f, rel: rel}
		switch {
		case mode.IsDir() || strings.HasSuffix(f.Name, "/"):
			p.kind = kindDir
			if f.UncompressedSize64 != 0 {
				return nil, refuse("directory entry %q has content", f.Name)
			}
		case mode&os.ModeSymlink != 0:
			p.kind = kindLink
			if f.UncompressedSize64 == 0 || f.UncompressedSize64 > maxLinkTarget {
				return nil, refuse("symlink %q has a %d byte target", f.Name, f.UncompressedSize64)
			}
		case mode.IsRegular():
			p.kind = kindFile
			// Keep the executable bits; never setuid/setgid/sticky (Perm drops
			// them) and never group/other write.
			p.perm = mode.Perm()&^0o022 | 0o600
		default:
			return nil, refuse("entry %q is a special file (%v)", f.Name, mode.Type())
		}
		if f.UncompressedSize64 > uint64(l.MaxEntry) {
			return nil, refuse("entry %q declares %d bytes, more than the per-entry limit of %d", f.Name, f.UncompressedSize64, l.MaxEntry)
		}
		total += f.UncompressedSize64
		if total > uint64(l.MaxTotal) {
			return nil, refuse("entries declare more than the %d byte total limit", l.MaxTotal)
		}
		key := strings.ToLower(rel) // macOS file systems are case-insensitive by default
		if _, dup := seen[key]; dup {
			return nil, refuse("duplicate entry %q", f.Name)
		}
		seen[key] = p.kind
		if p.kind != kindDir {
			off, err := f.DataOffset()
			if err != nil {
				return nil, refuse("entry %q has a bad local header: %v", f.Name, err)
			}
			end := off + int64(f.CompressedSize64)
			if off < 0 || int64(f.CompressedSize64) < 0 || end > archiveSize || end < off {
				return nil, refuse("entry %q points outside the archive", f.Name)
			}
			if end > off {
				spans = append(spans, span{off, end})
			}
		}
		plan = append(plan, p)
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	for i := 1; i < len(spans); i++ {
		if spans[i].start < spans[i-1].end {
			return nil, refuse("entries share compressed data")
		}
	}
	// Nothing may be placed under a file or a symlink: writing through a
	// symlink is how archives escape their destination.
	for _, p := range plan {
		for dir := path.Dir(p.rel); dir != "."; dir = path.Dir(dir) {
			if k, ok := seen[strings.ToLower(dir)]; ok && k != kindDir {
				return nil, refuse("entry %q is placed under a file or symlink %q", p.rel, dir)
			}
		}
	}
	links := map[string]string{}
	for i := range plan {
		if plan[i].kind != kindLink {
			continue
		}
		t, err := readLinkTarget(plan[i].f)
		if err != nil {
			return nil, err
		}
		plan[i].target = t
		links[strings.ToLower(plan[i].rel)] = t
	}
	for _, p := range plan {
		if p.kind == kindLink {
			if err := linkStaysInside(links, p.rel, p.target); err != nil {
				return nil, err
			}
		}
	}
	return plan, nil
}

func readLinkTarget(f *zip.File) (string, error) {
	rc, err := f.Open()
	if err != nil {
		return "", refuse("symlink %q: %v", f.Name, err)
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, maxLinkTarget+1))
	if err != nil {
		return "", refuse("symlink %q: %v", f.Name, err)
	}
	t := string(b)
	switch {
	case len(b) > maxLinkTarget || t == "":
		return "", refuse("symlink %q has a bad target length", f.Name)
	case strings.ContainsAny(t, "\\\x00"):
		return "", refuse("symlink %q target contains a backslash or NUL", f.Name)
	case strings.HasPrefix(t, "/") || (len(t) >= 2 && t[1] == ':'):
		return "", refuse("symlink %q points at the absolute path %q", f.Name, t)
	case !isASCII(t) || !isASCII(f.Name):
		// macOS file systems treat different Unicode spellings of a name
		// as one file, so a non-ASCII symlink could alias another entry in
		// ways the containment check cannot see. Official archives use
		// ASCII names for every symlink.
		return "", refuse("symlink %q has a non-ASCII name or target", f.Name)
	}
	return t, nil
}

// linkStaysInside resolves the symlink at rel the way the kernel would, also
// following the archive's other symlinks (".." after a symlink climbs from
// the symlink's target, not from its name), and refuses it when any step
// leaves the destination or the chain is too long.
func linkStaysInside(links map[string]string, rel, target string) error {
	cur := strings.Split(path.Dir(rel), "/")
	if path.Dir(rel) == "." {
		cur = nil
	}
	queue := strings.Split(target, "/")
	hops := 0
	for len(queue) > 0 {
		c := queue[0]
		queue = queue[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			if len(cur) == 0 {
				return refuse("symlink %q -> %q points outside the destination", rel, target)
			}
			cur = cur[:len(cur)-1]
			continue
		}
		cur = append(cur, c)
		t, ok := links[strings.ToLower(strings.Join(cur, "/"))]
		if !ok {
			continue
		}
		if hops++; hops > maxLinkHops {
			return refuse("symlink %q -> %q: too many levels of symlinks", rel, target)
		}
		cur = cur[:len(cur)-1]
		queue = append(strings.Split(t, "/"), queue...)
	}
	return nil
}

// extract unpacks the archive at archivePath into dest, an empty private
// directory. Directories and files are written first, symlinks last, so no
// file is ever written through a symlink; files are created exclusively and
// without following links.
func (m *Manager) extract(ctx context.Context, r Release, archivePath, dest string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return refuse("not a readable zip archive: %v", err)
	}
	defer zr.Close()
	plan, err := planArchive(&zr.Reader, fileSize(archivePath), m.limits)
	if err != nil {
		return err
	}
	var done, total int64
	for _, p := range plan {
		total += int64(p.f.UncompressedSize64)
	}
	m.report(r, "extract", 0, total, true)
	for _, p := range plan {
		if err := ctx.Err(); err != nil {
			return err
		}
		target := filepath.Join(dest, filepath.FromSlash(p.rel))
		switch p.kind {
		case kindDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case kindFile:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			n, err := writeEntry(p, target, m.limits.MaxEntry)
			if err != nil {
				return err
			}
			done += n
			m.report(r, "extract", done, total, false)
		}
	}
	for _, p := range plan {
		if p.kind != kindLink {
			continue
		}
		target := filepath.Join(dest, filepath.FromSlash(p.rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.Symlink(p.target, target); err != nil {
			return err
		}
	}
	m.report(r, "extract", done, total, true)
	return checkLinksOnDisk(dest, plan)
}

func writeEntry(p planned, target string, maxEntry int64) (int64, error) {
	rc, err := p.f.Open()
	if err != nil {
		return 0, refuse("entry %q: %v", p.rel, err)
	}
	defer rc.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY|oNoFollow, 0o600)
	if err != nil {
		return 0, err
	}
	limit := min(int64(p.f.UncompressedSize64), maxEntry)
	n, err := io.Copy(out, io.LimitReader(rc, limit+1))
	if err != nil {
		// Decompression and CRC failures mean a corrupt or hostile archive;
		// a write failure is reported as the archive's too, which only
		// costs a re-download.
		err = refuse("entry %q: %v", p.rel, err)
	} else if n != int64(p.f.UncompressedSize64) {
		err = refuse("entry %q holds %d bytes but declares %d", p.rel, n, p.f.UncompressedSize64)
	}
	if err == nil {
		// Reading to EOF makes archive/zip verify the entry's CRC-32.
		var one [1]byte
		if k, rerr := rc.Read(one[:]); k > 0 {
			err = refuse("entry %q is longer than it declares", p.rel)
		} else if rerr != nil && !errors.Is(rerr, io.EOF) {
			err = refuse("entry %q: %v", p.rel, rerr)
		}
	}
	if err == nil {
		err = out.Chmod(p.perm)
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return n, err
}

// checkLinksOnDisk resolves every created symlink with the real file system
// and refuses any that ends outside dest. It backs up linkStaysInside.
func checkLinksOnDisk(dest string, plan []planned) error {
	root, err := filepath.EvalSymlinks(dest)
	if err != nil {
		return err
	}
	for _, p := range plan {
		if p.kind != kindLink {
			continue
		}
		real, err := filepath.EvalSymlinks(filepath.Join(dest, filepath.FromSlash(p.rel)))
		if errors.Is(err, os.ErrNotExist) {
			// A dangling link could become live, through a file-system alias
			// the in-memory check missed, once its target appears.
			return refuse("symlink %q points at nothing in the archive", p.rel)
		}
		if err != nil {
			return refuse("symlink %q: %v", p.rel, err)
		}
		rel, err := filepath.Rel(root, real)
		if err != nil || !filepath.IsLocal(rel) && rel != "." {
			return refuse("symlink %q resolves outside the destination", p.rel)
		}
	}
	return nil
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
