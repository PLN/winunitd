//go:build windows

package runtime

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// AdministratorsEnabled reports whether the token of this process has
// Administrators enabled. In the limited token that UAC gives an administrator
// the group is there, but only to deny access.
func AdministratorsEnabled() (bool, error) {
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return false, err
	}
	return windows.Token(0).IsMember(admins)
}

const (
	mandatoryLabelACE = 0x11 // SYSTEM_MANDATORY_LABEL_ACE_TYPE
	labelNoWriteUp    = 0x1  // SYSTEM_MANDATORY_LABEL_NO_WRITE_UP

	inheritToAll = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE

	// dirWriteRights would let an account change, delete or re-permission a
	// directory or anything in it.
	dirWriteRights = windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.FILE_WRITE_EA | windows.FILE_WRITE_ATTRIBUTES |
		0x40 /* FILE_DELETE_CHILD */ | windows.DELETE | windows.WRITE_DAC | windows.WRITE_OWNER | windows.GENERIC_WRITE | windows.GENERIC_ALL
)

// CheckProtectedDir checks that only SYSTEM and processes with Administrators
// enabled can change the directory at path and what is created in it: it is no
// reparse point, SYSTEM or Administrators owns it, nobody else may write, and it
// carries the high label and passes that on. It changes nothing.
//
// Unlike the checks of the machine data root it does not trust the account of
// this process: limited processes of the same account are who it guards against.
func CheckProtectedDir(path string) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return fmt.Errorf("cannot open it: %w", err)
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("it is a reparse point")
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return errors.New("it is not a directory")
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.LABEL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	return checkProtectedDescriptor(sd)
}

func checkProtectedDescriptor(sd *windows.SECURITY_DESCRIPTOR) error {
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	if !systemOrAdministrators(owner) {
		return fmt.Errorf("its owner is %s, not SYSTEM or Administrators", owner)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return errors.New("it has no access list")
	}
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return err
		}
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE:
			continue
		case windows.ACCESS_ALLOWED_ACE_TYPE:
		default:
			return errors.New("its access list has an unsupported entry")
		}
		if sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart)); ace.Mask&dirWriteRights != 0 && !systemOrAdministrators(sid) {
			return fmt.Errorf("%s may write to it", sid)
		}
	}
	if !hasHighLabel(sd) {
		return errors.New("it lacks the high mandatory label")
	}
	return nil
}

func systemOrAdministrators(sid *windows.SID) bool {
	return sid != nil && (sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid))
}

// hasHighLabel reports whether sd carries a label that keeps processes below
// high integrity from writing to the directory and to what is created in it.
func hasHighLabel(sd *windows.SECURITY_DESCRIPTOR) bool {
	sacl, _, err := sd.SACL()
	if err != nil || sacl == nil {
		return false
	}
	for i := range uint32(sacl.AceCount) {
		// A label entry has the layout of an allowing one.
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(sacl, i, &ace) != nil || ace.Header.AceType != mandatoryLabelACE {
			continue
		}
		flags := ace.Header.AceFlags
		// Not SID.SubAuthority: it stops the race detector's pointer check here.
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		return ace.Mask&labelNoWriteUp != 0 && flags&windows.INHERIT_ONLY_ACE == 0 && flags&inheritToAll == inheritToAll &&
			(sid.IsWellKnown(windows.WinHighLabelSid) || sid.IsWellKnown(windows.WinSystemLabelSid))
	}
	return false
}
