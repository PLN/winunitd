//go:build windows

package protocol

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// A limited process of the same account can neither open the pipe of a manager
// with full rights nor give itself access as the pipe's owner.
func TestProtectedUserPipeKeepsOutLimitedProcesses(t *testing.T) {
	requireNonSystemTokenFixture(t)
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	if enabled, err := windows.Token(0).IsMember(admins); err != nil || !enabled {
		t.Skipf("needs a process with Administrators enabled to create a protected pipe (enabled=%t, %v)", enabled, err)
	}
	sid, err := CurrentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	protected := acceptOnTestPipe(t, func(name string) (net.Listener, error) { return ListenUserPipe(name, sid, true) })
	unlabelled := acceptOnTestPipe(t, func(name string) (net.Listener, error) {
		return ListenPipeSDDL(name, "O:"+sid+ControlPipeSDDL)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := DialPipe(ctx, protected)
	if err != nil {
		t.Fatalf("a process with full rights cannot connect: %v", err)
	}
	_ = conn.Close()

	asLimited(t, func() {
		if err := openTestPipe(protected, windows.GENERIC_READ|windows.GENERIC_WRITE); !errors.Is(err, windows.STATUS_ACCESS_DENIED) {
			t.Errorf("open as a limited process = %v, want access denied", err)
		}
		if err := openTestPipe(protected, windows.WRITE_DAC); !errors.Is(err, windows.STATUS_ACCESS_DENIED) {
			t.Errorf("open to change the access list = %v, want access denied", err)
		}
		// Shows that the attempt above fails because of the label only.
		if err := openTestPipe(unlabelled, windows.WRITE_DAC); err != nil {
			t.Errorf("the owner cannot change the access list of a pipe without a label: %v", err)
		}
	})
}

// acceptOnTestPipe creates a pipe with a unique name and accepts, and closes,
// every connection to it.
func acceptOnTestPipe(t *testing.T, listen func(name string) (net.Listener, error)) string {
	t.Helper()
	name := `\\.\pipe\winunitd-test\protected\` + rand.Text()
	lis, err := listen(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lis.Close() })
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return name
}

// openTestPipe opens a pipe with exactly the access asked for; CreateFile adds
// rights of its own, which hides that WRITE_DAC alone is granted. It waits for
// the pipe to accept.
func openTestPipe(name string, access uint32) error {
	path, err := windows.NewNTUnicodeString(`\??\pipe\` + name[len(`\\.\pipe\`):])
	if err != nil {
		return err
	}
	attributes := windows.OBJECT_ATTRIBUTES{ObjectName: path, Attributes: windows.OBJ_CASE_INSENSITIVE}
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	deadline := time.Now().Add(5 * time.Second)
	for {
		var h windows.Handle
		var status windows.IO_STATUS_BLOCK
		err := windows.NtCreateFile(&h, access, &attributes, &status, nil, 0,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.FILE_OPEN, 0, 0, 0)
		if err == nil {
			return windows.CloseHandle(h)
		}
		if errors.Is(err, windows.STATUS_ACCESS_DENIED) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// asLimited runs fn on a thread with a copy of this process's token as UAC
// limits it: Administrators only denies, no privileges, medium integrity.
func asLimited(t *testing.T, fn func()) {
	t.Helper()
	const access = windows.TOKEN_DUPLICATE | windows.TOKEN_QUERY | windows.TOKEN_ADJUST_DEFAULT | windows.TOKEN_IMPERSONATE
	var own windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), access, &own); err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	restricted, err := createRestrictedToken(own, []windows.SIDAndAttributes{{Sid: admins}})
	if err != nil {
		t.Fatal(err)
	}
	defer restricted.Close()
	var limited windows.Token
	if err := windows.DuplicateTokenEx(restricted, access, nil, windows.SecurityImpersonation, windows.TokenImpersonation, &limited); err != nil {
		t.Fatal(err)
	}
	defer limited.Close()
	medium, err := windows.CreateWellKnownSid(windows.WinMediumLabelSid)
	if err != nil {
		t.Fatal(err)
	}
	label := windows.Tokenmandatorylabel{Label: windows.SIDAndAttributes{Sid: medium, Attributes: windows.SE_GROUP_INTEGRITY}}
	if err := windows.SetTokenInformation(limited, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&label)), label.Size()); err != nil {
		t.Fatal(err)
	}
	runtime.LockOSThread()
	if err := windows.SetThreadToken(nil, limited); err != nil {
		runtime.UnlockOSThread()
		t.Fatal(err)
	}
	defer func() {
		if err := windows.RevertToSelf(); err != nil {
			t.Errorf("RevertToSelf: %v", err) // the thread stays locked and ends with the test
			return
		}
		runtime.UnlockOSThread()
	}()
	fn()
}
