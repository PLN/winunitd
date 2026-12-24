//go:build windows

package helper

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

func validDesktopName(name string) bool {
	value, ok := strings.CutPrefix(name, DesktopPrefix)
	if !ok {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 16 && value == strings.ToLower(value)
}

// validSID accepts only the canonical S-1-... form, which is safe to embed in
// an SDDL ACE. StringToSid alone also takes aliases such as BA.
func validSID(s string) bool {
	sid, err := windows.StringToSid(s)
	return err == nil && sid.String() == s
}

func runningAsLocalSystem() bool {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	return err == nil && user.User.Sid.IsWellKnown(windows.WinLocalSystemSid)
}

// serveDesktop runs only in an isolated SYSTEM process. Changing a
// process window station in the multithreaded broker is forbidden. This process
// performs no manager initialization, launches no workloads and owns no profile.
func serveDesktop(sid, name string, stdout io.Writer) error {
	if !runningAsLocalSystem() {
		return errors.New("SYSTEM required")
	}
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil {
		return err
	}
	if session != 0 || !validSID(sid) || !validDesktopName(name) {
		return errors.New("invalid desktop helper identity or name")
	}
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;SY)(A;;GA;;;" + sid + ")")
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: descriptor}
	user32 := windows.NewLazySystemDLL("user32.dll")
	namep, _ := windows.UTF16PtrFromString(name)
	// CWF_CREATE_ONLY rejects an existing station instead of trusting its ACL.
	station, _, err := user32.NewProc("CreateWindowStationW").Call(uintptr(unsafe.Pointer(namep)), 1, 0xF037F, uintptr(unsafe.Pointer(&sa)))
	if station == 0 {
		return fmt.Errorf("create private window station: %w", err)
	}
	defer user32.NewProc("CloseWindowStation").Call(station)
	previous, _, err := user32.NewProc("GetProcessWindowStation").Call()
	if previous == 0 {
		return err
	}
	selected, _, err := user32.NewProc("SetProcessWindowStation").Call(station)
	if selected == 0 {
		return fmt.Errorf("select private station: %w", err)
	}
	desktopName, _ := windows.UTF16PtrFromString("default")
	desktop, _, createErr := user32.NewProc("CreateDesktopW").Call(uintptr(unsafe.Pointer(desktopName)), 0, 0, 0, 0xF01FF, uintptr(unsafe.Pointer(&sa)))
	runtime.KeepAlive(namep)
	runtime.KeepAlive(desktopName)
	runtime.KeepAlive(descriptor)
	runtime.KeepAlive(sa)
	restored, _, restoreErr := user32.NewProc("SetProcessWindowStation").Call(previous)
	if desktop != 0 {
		defer user32.NewProc("CloseDesktop").Call(desktop)
	}
	if restored == 0 {
		return fmt.Errorf("restore helper station: %w", restoreErr)
	}
	if desktop == 0 {
		return fmt.Errorf("create private desktop: %w", createErr)
	}
	if _, err := io.WriteString(stdout, name+"\\default\n"); err != nil {
		return err
	}
	// The parent owns this process through nested kill-on-close jobs. Holding
	// the USER handles keeps the named desktop available throughout launch.
	hold()
	return nil
}
