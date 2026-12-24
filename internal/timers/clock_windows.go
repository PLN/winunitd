//go:build windows

package timers

import (
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modkernel32        = windows.NewLazySystemDLL("kernel32.dll")
	procGetTickCount64 = modkernel32.NewProc("GetTickCount64")
)

func platformSinceBoot() time.Duration {
	r, _, _ := procGetTickCount64.Call()
	return time.Duration(r) * time.Millisecond
}

// platformBootID is the boot counter of Windows, KUSER_SHARED_DATA.BootId. That
// page has the same address in every process and any account can read it. The
// copy in the registry is not used: on Windows 10 it is one ahead. An address
// that cannot be read is an error here, not a fault.
func platformBootID() uint32 {
	const address = 0x7FFE02C4
	var id uint32
	var n uintptr
	err := windows.ReadProcessMemory(windows.CurrentProcess(), address, (*byte)(unsafe.Pointer(&id)), unsafe.Sizeof(id), &n)
	if err != nil || n != unsafe.Sizeof(id) {
		return 0
	}
	return id
}
