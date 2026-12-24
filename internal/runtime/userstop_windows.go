//go:build windows

package runtime

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The system manager asks a user manager to stop with a manual-reset event
// named after the process ID. SYSTEM owns it and alone can set it; the user may
// only wait for it and read its owner. Any account can take the name first: the
// launcher then has no event, and the manager ignores one SYSTEM does not own,
// so that nobody else can ask for a stop.

func userStopName(pid int) string {
	return fmt.Sprintf(`Global\winunitd-user-stop-%d`, pid)
}

func userStopSDDL(sid string) string {
	const waitAndReadOwner = "0x00120000" // SYNCHRONIZE | READ_CONTROL
	return "O:SYD:P(A;;GA;;;SY)(A;;" + waitAndReadOwner + ";;;" + sid + ")"
}

func createUserStopEvent(name, sddl string) (windows.Handle, error) {
	namep, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return 0, fmt.Errorf("stop event descriptor: %w", err)
	}
	attrs := windows.SecurityAttributes{SecurityDescriptor: sd}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	event, err := windows.CreateEvent(&attrs, 1, 0, namep)
	if err != nil {
		if event != 0 { // somebody else's event of that name
			_ = windows.CloseHandle(event)
		}
		return 0, fmt.Errorf("create stop event %s: %w", name, err)
	}
	return event, nil
}

// UserStopRequested returns a channel that closes when the system manager asks
// this user manager to stop. It is already closed when that happened before the
// call, and nil when there is no event: the manager was started by hand.
func UserStopRequested() (<-chan struct{}, error) {
	return openUserStop(userStopName(int(windows.GetCurrentProcessId())), localSystemSID)
}

func openUserStop(name, owner string) (<-chan struct{}, error) {
	namep, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	event, err := windows.OpenEvent(windows.SYNCHRONIZE|windows.READ_CONTROL, false, namep)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open stop event %s: %w", name, err)
	}
	if err := checkEventOwner(event, owner); err != nil {
		_ = windows.CloseHandle(event)
		return nil, fmt.Errorf("stop event %s: %w", name, err)
	}
	asked := make(chan struct{})
	if state, err := windows.WaitForSingleObject(event, 0); err == nil && state == windows.WAIT_OBJECT_0 {
		_ = windows.CloseHandle(event)
		close(asked)
		return asked, nil
	}
	// The wait, and with it the handle, lasts until the process ends.
	go func() {
		if state, err := windows.WaitForSingleObject(event, windows.INFINITE); err == nil && state == windows.WAIT_OBJECT_0 {
			close(asked)
		}
	}()
	return asked, nil
}

func checkEventOwner(event windows.Handle, want string) error {
	sd, err := windows.GetSecurityInfo(event, windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read owner: %w", err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("read owner: %w", err)
	}
	if got := owner.String(); got != want {
		return fmt.Errorf("owned by %s, not %s; ignored", got, want)
	}
	return nil
}

// createStopEvent runs while the new manager is still suspended. A manager
// without the event runs as well; it is terminated without being asked.
func (p *userMgrProc) createStopEvent(spec UserManagerSpec) {
	if spec.stopEvent {
		p.stopEvent, p.stopErr = createUserStopEvent(userStopName(p.pid), userStopSDDL(p.sid))
	}
}

func (p *userMgrProc) RequestStop() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopErr != nil {
		return p.stopErr
	}
	if p.stopEvent == 0 {
		return ErrNoStopRequest
	}
	return windows.SetEvent(p.stopEvent)
}
