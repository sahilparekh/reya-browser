//go:build windows

package browser

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// FileVersionOutput returns "<product> <a.b.c.d>" for a browser executable without running it:
// chrome.exe --version prints nothing on Windows. It reads the file's version resource (the
// fixed file version and the ProductName string), and falls back to the highest version that
// names a directory or a .manifest file beside the executable. The result parses like
// --version output elsewhere.
func FileVersionOutput(path string) (string, error) {
	if v, product, err := versionResource(path); err == nil {
		if product == "" {
			product = productFromPath(path)
		}
		return product + " " + v, nil
	}
	if v := versionBeside(filepath.Dir(path)); v != "" {
		return productFromPath(path) + " " + v, nil
	}
	return "", fmt.Errorf("%s has no version resource and no version directory beside it", path)
}

func versionResource(path string) (version, product string, err error) {
	size, err := windows.GetFileVersionInfoSize(path, nil)
	if err != nil {
		return "", "", err
	}
	if size == 0 || size > 16<<20 {
		return "", "", errors.New("no version resource")
	}
	buf := make([]byte, size)
	block := unsafe.Pointer(&buf[0])
	if err := windows.GetFileVersionInfo(path, 0, size, block); err != nil {
		return "", "", err
	}
	var fixed *windows.VS_FIXEDFILEINFO
	var n uint32
	if err := windows.VerQueryValue(block, `\`, unsafe.Pointer(&fixed), &n); err != nil {
		return "", "", err
	}
	if fixed == nil || n < uint32(unsafe.Sizeof(*fixed)) || fixed.Signature != 0xFEEF04BD {
		return "", "", errors.New("bad fixed file info")
	}
	ms, ls := fixed.FileVersionMS, fixed.FileVersionLS
	version = fmt.Sprintf("%d.%d.%d.%d", ms>>16, ms&0xffff, ls>>16, ls&0xffff)
	if version == "0.0.0.0" {
		return "", "", errors.New("no file version")
	}
	return version, productName(block), nil
}

// productName reads ProductName in the resource's first language, or "".
func productName(block unsafe.Pointer) string {
	var trans *[2]uint16
	var n uint32
	if windows.VerQueryValue(block, `\VarFileInfo\Translation`, unsafe.Pointer(&trans), &n) != nil || trans == nil || n < 4 {
		return ""
	}
	key := fmt.Sprintf(`\StringFileInfo\%04x%04x\ProductName`, trans[0], trans[1])
	var s *uint16
	if windows.VerQueryValue(block, key, unsafe.Pointer(&s), &n) != nil || s == nil || n == 0 {
		return ""
	}
	return strings.TrimSpace(windows.UTF16PtrToString(s))
}
