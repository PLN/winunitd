//go:build windows

package userlevel

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

type windowsService struct{}

// Running asks the service control manager with no more rights than the query
// needs: signed-in users have those by default.
func (windowsService) Running(pid int) (bool, error) {
	manager, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return false, fmt.Errorf("open the service control manager: %w", err)
	}
	defer windows.CloseServiceHandle(manager)
	name, err := windows.UTF16PtrFromString("winunitd")
	if err != nil {
		return false, err
	}
	service, err := windows.OpenService(manager, name, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return false, fmt.Errorf("open the winunitd service: %w", err)
	}
	defer windows.CloseServiceHandle(service)
	var status windows.SERVICE_STATUS_PROCESS
	var needed uint32
	if err := windows.QueryServiceStatusEx(service, windows.SC_STATUS_PROCESS_INFO,
		(*byte)(unsafe.Pointer(&status)), uint32(unsafe.Sizeof(status)), &needed); err != nil {
		return false, fmt.Errorf("query the winunitd service: %w", err)
	}
	return status.CurrentState == windows.SERVICE_RUNNING && int(status.ProcessId) == pid, nil
}
