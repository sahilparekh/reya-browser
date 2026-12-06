//go:build windows

package osperm_test

// Review tests: Windows access-list semantics osperm must get right. They run on the Windows CI
// job.

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// addACE adds one allow entry for sid with the given rights and ACE inheritance flags to path's
// access list, keeping what is there.
func addACE(t *testing.T, path string, sidType windows.WELL_KNOWN_SID_TYPE, rights windows.ACCESS_MASK, inherit uint32) {
	t.Helper()
	sid, err := windows.CreateWellKnownSid(sidType)
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	old, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: rights,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       inherit,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
			TrusteeValue: windows.TrusteeValueFromSID(sid),
		},
	}}, old)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
}

// RestrictFile is called on handles from os.CreateTemp / os.OpenFile (token, API keys, cluster,
// vault, webhook key, vault key file). Go opens those with GENERIC_READ|GENERIC_WRITE (or the
// append rights), never WRITE_DAC, and NtSetSecurityObject needs WRITE_DAC on the handle for
// DACL_SECURITY_INFORMATION, so every such call fails with ERROR_ACCESS_DENIED.
func TestReviewRestrictFileOnGoHandle(t *testing.T) {
	dir := t.TempDir()
	f, err := os.CreateTemp(dir, ".token-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := osperm.RestrictFile(f, 0o600); err != nil {
		t.Errorf("RestrictFile on an os.CreateTemp handle: %v (the handle has no WRITE_DAC)", err)
	}
	g, err := os.OpenFile(filepath.Join(dir, "daemon.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if err := osperm.RestrictFile(g, 0o600); err != nil {
		t.Errorf("RestrictFile on an O_APPEND handle: %v (the handle has no WRITE_DAC)", err)
	}
}

// A directory whose access list has an inherit-only entry granting Everyone read on files
// (OBJECT_INHERIT|INHERIT_ONLY) is reported private, yet every file created in it (the token,
// a temporary key file, the daemon log, the socket) starts readable by Everyone. Such an entry
// arrives by inheritance whenever a parent folder carries an (OI)-only grant.
func TestReviewInheritOnlyDirEntryIgnored(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "run")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := osperm.Restrict(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	addACE(t, dir, windows.WinWorldSid, windows.GENERIC_READ, windows.OBJECT_INHERIT_ACE|windows.INHERIT_ONLY_ACE)
	fi, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	dirOpen := osperm.TooOpen(dir, fi, 0o077)
	needs := osperm.NeedsRestrict(dir, fi, 0o700)

	p := filepath.Join(dir, "secret")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	pfi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	if !osperm.TooOpen(p, pfi, 0o077) {
		t.Skip("the new file did not inherit the Everyone entry; nothing to show")
	}
	if !dirOpen || !needs {
		t.Errorf("directory with an inheritable Everyone:read entry reported private (TooOpen=%v NeedsRestrict=%v), "+
			"but a file created in it is readable by Everyone", dirOpen, needs)
	}
}

// Sanity of the semantics the package documents, so a regression is caught on the Windows
// runner: NULL DACL is open, empty DACL is private, an Everyone or Users grant is open, an
// inherit-only grant on a file is ignored, a deny entry alone is private.
func TestReviewDescribeSemantics(t *testing.T) {
	mk := func(t *testing.T) string {
		p := filepath.Join(t.TempDir(), "f")
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := osperm.Restrict(p, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	open := func(t *testing.T, p string) bool {
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		return osperm.TooOpen(p, fi, 0o077)
	}
	t.Run("null DACL is open", func(t *testing.T) {
		p := mk(t)
		if err := windows.SetNamedSecurityInfo(p, windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, nil, nil); err != nil {
			t.Skip("cannot set a NULL DACL:", err)
		}
		if !open(t, p) {
			t.Error("NULL DACL reported private")
		}
	})
	t.Run("empty DACL is private", func(t *testing.T) {
		p := mk(t)
		// ACLFromEntries(nil, nil) yields a NULL DACL (and x/sys dereferences it), so build the
		// empty list by hand: revision 2, size 8, no entries.
		raw := []byte{2, 0, 8, 0, 0, 0, 0, 0}
		empty := (*windows.ACL)(unsafe.Pointer(&raw[0]))
		if err := windows.SetNamedSecurityInfo(p, windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, empty, nil); err != nil {
			t.Fatal(err)
		}
		if open(t, p) {
			t.Error("empty DACL reported open")
		}
	})
	for _, c := range []struct {
		name string
		sid  windows.WELL_KNOWN_SID_TYPE
	}{{"Everyone", windows.WinWorldSid}, {"Users", windows.WinBuiltinUsersSid},
		{"Authenticated Users", windows.WinAuthenticatedUserSid}, {"INTERACTIVE", windows.WinInteractiveSid},
		{"ALL APPLICATION PACKAGES", windows.WinBuiltinAnyPackageSid}} {
		t.Run(c.name+" read is open", func(t *testing.T) {
			p := mk(t)
			addACE(t, p, c.sid, windows.FILE_READ_DATA, windows.NO_INHERITANCE)
			if !open(t, p) {
				t.Errorf("%s:FILE_READ_DATA reported private", c.name)
			}
		})
	}
	t.Run("Everyone WRITE_DAC only is open", func(t *testing.T) {
		p := mk(t)
		addACE(t, p, windows.WinWorldSid, windows.WRITE_DAC, windows.NO_INHERITANCE)
		if !open(t, p) {
			t.Error("Everyone:WRITE_DAC reported private")
		}
		fi, _ := os.Lstat(p)
		if !osperm.TooOpen(p, fi, 0o022) {
			t.Error("Everyone:WRITE_DAC not reported as write access")
		}
	})
	t.Run("deny-only DACL is private", func(t *testing.T) {
		p := mk(t)
		everyone, err := windows.CreateWellKnownSid(windows.WinWorldSid)
		if err != nil {
			t.Fatal(err)
		}
		acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.DENY_ACCESS,
			Inheritance:       windows.NO_INHERITANCE,
			Trustee: windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeType: windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
				TrusteeValue: windows.TrusteeValueFromSID(everyone)},
		}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.SetNamedSecurityInfo(p, windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
			t.Fatal(err)
		}
		if open(t, p) {
			t.Error("deny-only DACL reported open")
		}
	})
	t.Run("Everyone READ_CONTROL only is private", func(t *testing.T) {
		p := mk(t)
		addACE(t, p, windows.WinWorldSid, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES, windows.NO_INHERITANCE)
		if open(t, p) {
			t.Error("Everyone:READ_CONTROL|FILE_READ_ATTRIBUTES reported open")
		}
	})
}
