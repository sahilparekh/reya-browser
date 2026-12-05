//go:build windows

package selfupdate

import (
	"io/fs"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

const safeExample = `%LOCALAPPDATA%\Programs\reya-browser (where install.ps1 puts it)`

// binWriteRights let a principal change a file, add files to a directory (a DLL beside the
// binary), or delete or rename what it holds.
const binWriteRights = windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.FILE_WRITE_EA |
	0x40 | // FILE_DELETE_CHILD
	windows.FILE_WRITE_ATTRIBUTES | windows.DELETE | windows.WRITE_DAC |
	windows.WRITE_OWNER | windows.GENERIC_WRITE | windows.GENERIC_ALL

// trustedInstaller is NT SERVICE\TrustedInstaller, which owns and may change Program Files.
const trustedInstaller = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"

var binTrusted = sync.OnceValues(func() ([]*windows.SID, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	user, err := u.User.Sid.Copy()
	if err != nil {
		return nil, err
	}
	sids := []*windows.SID{user}
	for _, t := range []windows.WELL_KNOWN_SID_TYPE{windows.WinLocalSystemSid, windows.WinBuiltinAdministratorsSid} {
		s, err := windows.CreateWellKnownSid(t)
		if err != nil {
			return nil, err
		}
		sids = append(sids, s)
	}
	ti, err := windows.StringToSid(trustedInstaller)
	if err != nil {
		return nil, err
	}
	return append(sids, ti), nil
})

func binTrusts(sids []*windows.SID, sid *windows.SID) bool {
	for _, s := range sids {
		if sid != nil && sid.Equals(s) {
			return true
		}
	}
	return false
}

// binDescriptor reads p's own owner and access list (never a link's target).
func binDescriptor(p string) (*windows.SECURITY_DESCRIPTOR, error) {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.READ_CONTROL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(h)
	return windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
}

// unsafeEntry says why p may be changed by another account, or "". Anything that cannot be
// read or judged counts as unsafe.
func unsafeEntry(p string, _ fs.FileInfo) string {
	if why := foreignOwner(p, nil); why != "" {
		return why
	}
	trusted, err := binTrusted()
	if err != nil {
		return "cannot be checked (" + err.Error() + ")"
	}
	sd, err := binDescriptor(p)
	if err != nil {
		return "cannot be checked (" + err.Error() + ")"
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return "has no access list (everyone may change it)"
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return "has an access list that cannot be read"
		}
		if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE:
			continue
		case windows.ACCESS_ALLOWED_ACE_TYPE:
		default:
			return "has an access entry that cannot be judged"
		}
		if ace.Mask&binWriteRights == 0 {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !binTrusts(trusted, sid) {
			return "is writable by " + sidName(sid)
		}
	}
	return ""
}

// foreignOwner says p belongs to an account other than this user, SYSTEM, Administrators and
// TrustedInstaller, or "".
func foreignOwner(p string, _ fs.FileInfo) string {
	trusted, err := binTrusted()
	if err != nil {
		return "cannot be checked (" + err.Error() + ")"
	}
	sd, err := binDescriptor(p)
	if err != nil {
		return "cannot be checked (" + err.Error() + ")"
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return "has an owner that cannot be read"
	}
	if !binTrusts(trusted, owner) {
		return "belongs to " + sidName(owner) + ", not to you"
	}
	return ""
}

func sidName(sid *windows.SID) string {
	if acct, dom, _, err := sid.LookupAccount(""); err == nil {
		if dom != "" {
			return dom + `\` + acct
		}
		return acct
	}
	return sid.String()
}
