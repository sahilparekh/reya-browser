//go:build windows

package osperm

import (
	"errors"
	"io/fs"
	"os"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Access rights that let a principal change a file or what it holds. Anything that is neither
// one of these nor harmless (see harmless) counts as read access.
const writeRights = windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.FILE_WRITE_EA |
	0x40 | // FILE_DELETE_CHILD
	windows.FILE_WRITE_ATTRIBUTES | windows.DELETE | windows.WRITE_DAC |
	windows.WRITE_OWNER | windows.GENERIC_WRITE | windows.GENERIC_ALL

// harmless rights reveal nothing of a file's content: reading its attributes and its security
// descriptor, and waiting on it.
const harmless = windows.FILE_READ_ATTRIBUTES | windows.READ_CONTROL | windows.SYNCHRONIZE

type principals struct {
	user, system, admins *windows.SID
	creatorOwner         *windows.SID
}

var trusted = sync.OnceValues(func() (principals, error) {
	tok := windows.GetCurrentProcessToken()
	u, err := tok.GetTokenUser()
	if err != nil {
		return principals{}, err
	}
	user, err := u.User.Sid.Copy()
	if err != nil {
		return principals{}, err
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return principals{}, err
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return principals{}, err
	}
	creator, err := windows.CreateWellKnownSid(windows.WinCreatorOwnerSid)
	if err != nil {
		return principals{}, err
	}
	return principals{user: user, system: system, admins: admins, creatorOwner: creator}, nil
})

func (p principals) trusts(sid *windows.SID) bool {
	return sid != nil && (sid.Equals(p.user) || sid.Equals(p.system) || sid.Equals(p.admins))
}

// CurrentUserSID returns the string form of this process's user SID.
func CurrentUserSID() (string, error) {
	p, err := trusted()
	if err != nil {
		return "", err
	}
	return p.user.String(), nil
}

const ownerAndDACL = windows.OWNER_SECURITY_INFORMATION | windows.DACL_SECURITY_INFORMATION

// describe judges a security descriptor. For a directory, entries that only its future
// contents inherit (object or container inherit, including inherit-only ones) count as well:
// a directory whose list hands Everyone read to each new file is not private, though no entry
// grants anything on the directory itself. On a file, inherit-only entries apply to nothing.
func describe(sd *windows.SECURITY_DESCRIPTOR, mask fs.FileMode, isDir bool) (ownedByOther, tooOpen bool) {
	p, err := trusted()
	if err != nil {
		return true, true
	}
	owner, _, err := sd.Owner()
	ownedByOther = err != nil || !p.trusts(owner)
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		// No access list at all: everyone has full access.
		return ownedByOther, true
	}
	rights := windows.ACCESS_MASK(^uint32(harmless))
	if mask&0o044 == 0 && mask&0o022 != 0 {
		rights = writeRights
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return ownedByOther, true
		}
		flags := ace.Header.AceFlags
		inheritable := flags&(windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE) != 0
		if flags&windows.INHERIT_ONLY_ACE != 0 && !(isDir && inheritable) {
			continue // applies to children only, and a file has none
		}
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE:
			continue
		case windows.ACCESS_ALLOWED_ACE_TYPE:
		default:
			// Object, callback and conditional entries are not expected on files; whatever
			// they grant cannot be judged here, so the file is not private.
			return ownedByOther, true
		}
		if ace.Mask&rights == 0 {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !p.trusts(sid) && !(inheritable && sid.Equals(p.creatorOwner)) {
			// CREATOR OWNER grants nothing on the directory and, to what is created inside, only
			// to its creator.
			return ownedByOther, true
		}
	}
	return ownedByOther, false
}

// openNoFollow opens path itself, never what a reparse point (symbolic link, junction, AF_UNIX
// socket) stands for, with the given access, for reading or changing its security descriptor.
func openNoFollow(path string, access uint32) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(p, access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
}

func inspectPath(path string, mask fs.FileMode) (bool, bool) {
	h, err := openNoFollow(path, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return true, true
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return true, true
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, ownerAndDACL)
	if err != nil {
		return true, true
	}
	return describe(sd, mask, info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0)
}

func inspectFile(f *os.File, mask fs.FileMode) (bool, bool) {
	if f == nil {
		return true, true
	}
	fi, err := f.Stat()
	if err != nil {
		return true, true
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT, ownerAndDACL)
	if err != nil {
		return true, true
	}
	return describe(sd, mask, fi.IsDir())
}

// TooOpen reports whether the access list of path grants a user other than the current one,
// SYSTEM or Administrators the access mask stands for: write access when mask names write bits
// only (0o022), any access that reveals content otherwise. An unreadable security descriptor
// counts as too open.
func TooOpen(path string, _ fs.FileInfo, mask fs.FileMode) bool {
	_, open := inspectPath(path, mask)
	return open
}

// TooOpenFile is TooOpen for an open file.
func TooOpenFile(f *os.File, _ fs.FileInfo, mask fs.FileMode) bool {
	_, open := inspectFile(f, mask)
	return open
}

// OwnedByOther reports whether path is owned by anyone but the current user, SYSTEM or the
// Administrators group. An unreadable owner counts as another's.
func OwnedByOther(path string, _ fs.FileInfo) bool {
	other, _ := inspectPath(path, 0o077)
	return other
}

// OwnedByOtherFile is OwnedByOther for an open file.
func OwnedByOtherFile(f *os.File, _ fs.FileInfo) bool {
	other, _ := inspectFile(f, 0o077)
	return other
}

// PrivateACL returns a protected-to-be access list granting full control to the current user,
// SYSTEM and Administrators; with inherit, files and folders created inside inherit it.
func PrivateACL(inherit bool) (*windows.ACL, error) {
	p, err := trusted()
	if err != nil {
		return nil, err
	}
	flags := uint32(windows.NO_INHERITANCE)
	if inherit {
		flags = windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT
	}
	var entries []windows.EXPLICIT_ACCESS
	for _, sid := range []*windows.SID{p.user, p.system, p.admins} {
		entries = append(entries, windows.EXPLICIT_ACCESS{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.SET_ACCESS,
			Inheritance:       flags,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(sid),
			},
		})
	}
	return windows.ACLFromEntries(entries, nil)
}

// PrivateSecurityAttributes returns security attributes for CreateFile, CreateDirectory or
// CreateNamedPipe that give the new object the private access list from the start.
func PrivateSecurityAttributes(inherit bool) (*windows.SecurityAttributes, error) {
	acl, err := PrivateACL(inherit)
	if err != nil {
		return nil, err
	}
	sd, err := windows.NewSecurityDescriptor()
	if err != nil {
		return nil, err
	}
	if err := sd.SetDACL(acl, true, false); err != nil {
		return nil, err
	}
	if err := sd.SetControl(windows.SE_DACL_PROTECTED, windows.SE_DACL_PROTECTED); err != nil {
		return nil, err
	}
	return &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}, nil
}

const protectedDACL = windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION

// Restrict replaces the access list of path with the private one (inherited by what is created
// inside a directory from then on) and stops it inheriting from its parent. It acts on path
// itself, never on what a reparse point leads to. The mode is ignored.
func Restrict(path string, _ fs.FileMode) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return &fs.PathError{Op: "restrict", Path: path, Err: errors.New("is a symbolic link")}
	}
	acl, err := PrivateACL(fi.IsDir())
	if err != nil {
		return err
	}
	if fi.IsDir() {
		// A plain directory (Lstat saw no reparse point): set by name, which also hands the new
		// inheritable entries down to what the directory already holds.
		if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, protectedDACL, nil, nil, acl, nil); err != nil {
			return &fs.PathError{Op: "restrict", Path: path, Err: err}
		}
		return nil
	}
	h, err := openNoFollow(path, windows.READ_CONTROL|windows.WRITE_DAC)
	if err != nil {
		return &fs.PathError{Op: "restrict", Path: path, Err: err}
	}
	defer windows.CloseHandle(h)
	if err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, protectedDACL, nil, nil, acl, nil); err != nil {
		return &fs.PathError{Op: "restrict", Path: path, Err: err}
	}
	return nil
}

// RestrictFile is Restrict for an open file. A handle from os.OpenFile or os.CreateTemp lacks
// the right to change the access list (WRITE_DAC), so the file is opened again by name with that
// right, without following a reparse point, and changed only if it is still the same file.
// New files that will hold secrets should be created private instead (CreatePrivate,
// CreateTempPrivate, OpenAppendPrivate); this is for an existing file found too open.
func RestrictFile(f *os.File, _ fs.FileMode) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	acl, err := PrivateACL(fi.IsDir())
	if err != nil {
		return err
	}
	h, err := openNoFollow(f.Name(), windows.READ_CONTROL|windows.WRITE_DAC)
	if err != nil {
		return &fs.PathError{Op: "restrict", Path: f.Name(), Err: err}
	}
	defer windows.CloseHandle(h)
	var a, b windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &a); err != nil {
		return &fs.PathError{Op: "restrict", Path: f.Name(), Err: err}
	}
	if err := windows.GetFileInformationByHandle(h, &b); err != nil {
		return &fs.PathError{Op: "restrict", Path: f.Name(), Err: err}
	}
	if a.VolumeSerialNumber != b.VolumeSerialNumber || a.FileIndexHigh != b.FileIndexHigh || a.FileIndexLow != b.FileIndexLow {
		return &fs.PathError{Op: "restrict", Path: f.Name(), Err: errors.New("the file was replaced while open")}
	}
	if err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, protectedDACL, nil, nil, acl, nil); err != nil {
		return &fs.PathError{Op: "restrict", Path: f.Name(), Err: err}
	}
	return nil
}

// NeedsRestrict reports whether path should be restricted: someone other than the current user,
// SYSTEM or Administrators can reach it, or its owner is another user's. The mode is ignored.
func NeedsRestrict(path string, _ fs.FileInfo, _ fs.FileMode) bool {
	other, open := inspectPath(path, 0o077)
	return other || open
}

// isSharingViolation reports the errors Windows gives while another process has a file open
// in a way that blocks the operation.
func isSharingViolation(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
