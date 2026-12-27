package winsecurestore

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Ruling G. A GENERIC_READ handle is sufficient for an *exclusive* byte
// lock. The same file descriptor is used for all machine objects, including
// locks regardless of their name or purpose. Never pass pipe SDDL here.
const (
	DirectorySDDL   = "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"
	MachineLockDACL = "D:P(A;;FA;;;SY)(A;;FA;;;BA)"
	MachineFileSDDL = "O:BA" + MachineLockDACL
	fileAllAccess   = 0x1f01ff // FILE_ALL_ACCESS, not GENERIC_ALL
)

var ErrUntrusted = errors.New("untrusted machine object")

func creationDescriptor(kind ObjectKind) (*windows.SECURITY_DESCRIPTOR, error) {
	sddl := MachineFileSDDL
	if kind == Directory {
		sddl = DirectorySDDL
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return nil, err
	}
	return sd, verifyDescriptor(sd, kind)
}

func trustedOwner(sd *windows.SECURITY_DESCRIPTOR, allowSystem bool) bool {
	owner, _, err := sd.Owner()
	return err == nil && owner != nil && (owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
		(allowSystem && owner.IsWellKnown(windows.WinLocalSystemSid)))
}

func verifyDescriptor(sd *windows.SECURITY_DESCRIPTOR, kind ObjectKind) error {
	if sd == nil || !sd.IsValid() || !trustedOwner(sd, false) {
		return ErrUntrusted
	}
	return verifyDACL(sd, kind)
}

func verifyDACL(sd *windows.SECURITY_DESCRIPTOR, kind ObjectKind) error {
	const required = windows.SE_DACL_PRESENT | windows.SE_DACL_PROTECTED
	control, _, err := sd.Control()
	if err != nil || control&required != required || control&windows.SE_DACL_DEFAULTED != 0 {
		return ErrUntrusted
	}
	acl, defaulted, err := sd.DACL()
	if err != nil || defaulted || acl == nil || acl.AceCount != 2 {
		return ErrUntrusted
	}
	var flags uint8
	if kind == Directory {
		flags = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	}
	for index, expected := range [...]windows.WELL_KNOWN_SID_TYPE{windows.WinLocalSystemSid, windows.WinBuiltinAdministratorsSid} {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, uint32(index), &ace); err != nil ||
			ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE ||
			ace.Header.AceFlags != flags || ace.Mask != fileAllAccess {
			return ErrUntrusted
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !sid.IsWellKnown(expected) || int(ace.Header.AceSize) != int(unsafe.Offsetof(ace.SidStart))+sid.Len() {
			return ErrUntrusted
		}
	}
	return nil
}

func verifyACL(h windows.Handle, kind ObjectKind) error {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	return verifyDescriptor(sd, kind)
}

// The pre-existing ProgramData directory and legacy import roots are not
// machine objects created by us. Check their owners separately.
func verifyParentOwner(h windows.Handle) error {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	if !trustedOwner(sd, true) {
		return ErrUntrusted
	}
	return nil
}
