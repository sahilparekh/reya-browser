//go:build windows

package replay

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// errReparsePoint is returned for a path whose last element is a symbolic link, junction or
// other reparse point.
var errReparsePoint = errors.New("replay: the script is a link or reparse point")

// openNoFollow opens a file for reading without following a reparse point (symbolic link or
// junction) at the last path element, and refuses one: the handle is opened on the link itself
// (FILE_FLAG_OPEN_REPARSE_POINT), and its attributes are checked on that handle.
func openNoFollow(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		windows.CloseHandle(h)
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		windows.CloseHandle(h)
		return nil, &os.PathError{Op: "open", Path: path, Err: errReparsePoint}
	}
	return os.NewFile(uintptr(h), path), nil
}
