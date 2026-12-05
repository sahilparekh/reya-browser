package selfupdate

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
)

// BinaryName is the program's file name inside a release archive and on disk.
const BinaryName = "reya-browser"

// checkEntryName refuses archive entry names that could point outside the directory they are
// extracted to: absolute paths, ".." parts, backslashes and control characters.
func checkEntryName(name string) error {
	switch {
	case name == "":
		return errors.New("an archive entry has no name")
	case strings.HasPrefix(name, "/"), strings.ContainsRune(name, '\\'):
		return fmt.Errorf("archive entry %q has an unsafe path", name)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("archive entry %q has an unsafe path", name)
		}
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return fmt.Errorf("archive entry %q has an unsafe path", name)
		}
	}
	return nil
}

// extractBinary copies the reya-browser binary out of a release archive into w, writing at most
// limit bytes. Every entry's name is checked, and an archive with an unsafe one is refused
// whole; only a regular file named reya-browser at the top is taken, nothing else is written.
func extractBinary(archive string, w io.Writer, limit int64) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("the archive is not gzip: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	found := false
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("reading the archive: %w", err)
		}
		if err := checkEntryName(h.Name); err != nil {
			return err
		}
		if h.Typeflag == tar.TypeSymlink || h.Typeflag == tar.TypeLink {
			if err := checkEntryName(h.Linkname); err != nil || path.IsAbs(h.Linkname) {
				return fmt.Errorf("archive entry %q links to an unsafe path %q", h.Name, h.Linkname)
			}
		}
		if path.Clean(h.Name) != BinaryName {
			continue
		}
		if h.Typeflag != tar.TypeReg || found {
			return fmt.Errorf("the archive's %s entry is not a single regular file", BinaryName)
		}
		if h.Size > limit {
			return fmt.Errorf("the archive's %s is %d bytes, more than the %d allowed", BinaryName, h.Size, limit)
		}
		n, err := io.Copy(w, io.LimitReader(tr, limit+1))
		if err != nil {
			return diskFull(err)
		}
		if n > limit || n != h.Size {
			return fmt.Errorf("the archive's %s is not the size its header says", BinaryName)
		}
		found = true
	}
	if !found {
		return fmt.Errorf("the archive holds no %s binary", BinaryName)
	}
	return nil
}
