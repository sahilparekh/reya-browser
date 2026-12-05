package selfupdate

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"runtime"
	"strings"
)

// BinaryName is the program's file name inside a release archive and on disk.
const BinaryName = "reya-browser"

// binaryFile is the program's file name for goos: reya-browser.exe on Windows.
func binaryFile(goos string) string {
	if goos == "windows" {
		return BinaryName + ".exe"
	}
	return BinaryName
}

// archiveExt is the release archive format for goos: .zip for Windows, .tar.gz elsewhere.
func archiveExt(goos string) string {
	if goos == "windows" {
		return ".zip"
	}
	return ".tar.gz"
}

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
// whole; only a regular file named reya-browser (reya-browser.exe on Windows) at the top is
// taken, nothing else is written. A zip archive (Windows releases) is told by its signature.
func extractBinary(archive string, w io.Writer, limit int64) error {
	return extractBinaryNamed(archive, binaryName, w, limit)
}

// binaryName is the file extractBinary takes from an archive; tests change it.
var binaryName = binaryFile(runtime.GOOS)

func extractBinaryNamed(archive, name string, w io.Writer, limit int64) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	var sig [4]byte
	if n, _ := io.ReadFull(f, sig[:]); n == 4 && bytes.Equal(sig[:], []byte("PK\x03\x04")) {
		return extractZip(f, name, w, limit)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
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
		if path.Clean(h.Name) != name {
			continue
		}
		if h.Typeflag != tar.TypeReg || found {
			return fmt.Errorf("the archive's %s entry is not a single regular file", name)
		}
		if h.Size > limit {
			return fmt.Errorf("the archive's %s is %d bytes, more than the %d allowed", name, h.Size, limit)
		}
		n, err := io.Copy(w, io.LimitReader(tr, limit+1))
		if err != nil {
			return diskFull(err)
		}
		if n > limit || n != h.Size {
			return fmt.Errorf("the archive's %s is not the size its header says", name)
		}
		found = true
	}
	if !found {
		return fmt.Errorf("the archive holds no %s binary", name)
	}
	return nil
}

// extractZip is extractBinary for a zip archive, with the same rules: every name is checked
// first, and only one regular file named name at the top is copied out.
func extractZip(f *os.File, name string, w io.Writer, limit int64) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	zr, err := zip.NewReader(f, fi.Size())
	if err != nil {
		return fmt.Errorf("the archive is not a zip: %w", err)
	}
	var bin *zip.File
	for _, e := range zr.File {
		if err := checkEntryName(e.Name); err != nil {
			return err
		}
		if path.Clean(e.Name) != name {
			continue
		}
		if !e.Mode().IsRegular() || bin != nil {
			return fmt.Errorf("the archive's %s entry is not a single regular file", name)
		}
		bin = e
	}
	if bin == nil {
		return fmt.Errorf("the archive holds no %s binary", name)
	}
	if bin.UncompressedSize64 > uint64(limit) {
		return fmt.Errorf("the archive's %s is %d bytes, more than the %d allowed", name, bin.UncompressedSize64, limit)
	}
	rc, err := bin.Open()
	if err != nil {
		return fmt.Errorf("reading the archive: %w", err)
	}
	defer rc.Close()
	n, err := io.Copy(w, io.LimitReader(rc, limit+1))
	if err != nil {
		if errors.Is(err, zip.ErrChecksum) || errors.Is(err, zip.ErrFormat) {
			return fmt.Errorf("reading the archive: %w", err)
		}
		return diskFull(err)
	}
	if n > limit || uint64(n) != bin.UncompressedSize64 {
		return fmt.Errorf("the archive's %s is not the size its header says", name)
	}
	return nil
}
