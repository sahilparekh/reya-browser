//go:build windows

package permtest

import (
	"io/fs"
	"os"

	"golang.org/x/sys/windows"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// Chmod makes path private (mode with no group or other bits) or grants Everyone access to it:
// read, plus write when mode has group or other write bits.
func Chmod(path string, mode fs.FileMode) error {
	if mode&0o077 == 0 {
		return osperm.Restrict(path, mode)
	}
	everyone, err := windows.CreateWellKnownSid(windows.WinWorldSid)
	if err != nil {
		return err
	}
	access := windows.ACCESS_MASK(windows.GENERIC_READ | windows.GENERIC_EXECUTE)
	if mode&0o022 != 0 {
		access |= windows.GENERIC_WRITE
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	old, _, err := sd.DACL()
	if err != nil {
		return err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	inherit := uint32(windows.NO_INHERITANCE)
	if fi.IsDir() {
		inherit = windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT
	}
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: access,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       inherit,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
			TrusteeValue: windows.TrusteeValueFromSID(everyone),
		},
	}}, old)
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}

func perm(path string, fi fs.FileInfo) fs.FileMode {
	switch {
	case !osperm.TooOpen(path, fi, 0o077):
		if fi.IsDir() {
			return 0o700
		}
		return 0o600
	case osperm.TooOpen(path, fi, 0o022):
		if fi.IsDir() {
			return 0o777
		}
		return 0o666
	case fi.IsDir():
		return 0o755
	}
	return 0o644
}

// describe returns the owner and access list of path in SDDL, with the current user's SID, for
// failure messages.
func describe(path string) string {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return "security descriptor unreadable: " + err.Error()
	}
	me, _ := osperm.CurrentUserSID()
	return sd.String() + " (current user " + me + ")"
}
