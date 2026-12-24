//go:build windows

package protocol

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

func TestDialPipeUsesWinioIdentification(t *testing.T) {
	t.Parallel()
	if winio.PipeImpLevel(PipeDialImpLevel) != winio.PipeImpLevelIdentification {
		t.Fatalf("PipeDialImpLevel = 0x%x, want winio.PipeImpLevelIdentification 0x%x",
			PipeDialImpLevel, winio.PipeImpLevelIdentification)
	}
	if winio.PipeImpLevel(PipeDialImpLevel) == winio.PipeImpLevelAnonymous {
		t.Fatal("DialPipe must not use PipeImpLevelAnonymous")
	}
}

func TestListenPipeRejectsRemoteClients(t *testing.T) {
	requireElevatedControlPipe(t)
	name := fmt.Sprintf(`\\.\pipe\winunitd-flag-%d-%d`, os.Getpid(), time.Now().UnixNano())
	lis, client, server := listenDialKeep(t, func() (net.Listener, error) {
		return ListenPipe(name)
	}, name)
	defer lis.Close()
	defer client.Close()
	defer server.Close()

	if !pipeRejectsRemoteOn(t, client, server) {
		t.Fatal("PIPE_REJECT_REMOTE_CLIENTS / FILE_PIPE_REJECT_REMOTE_CLIENTS must be set")
	}
}

func TestListenPipeSDDLRejectsRemoteClients(t *testing.T) {
	sid, err := CurrentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	sddl, err := UserPipeSDDL(sid)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf(`\\.\pipe\winunitd-user-flag-%d-%d`, os.Getpid(), time.Now().UnixNano())
	lis, client, server := listenDialKeep(t, func() (net.Listener, error) {
		return ListenPipeSDDL(name, sddl)
	}, name)
	defer lis.Close()
	defer client.Close()
	defer server.Close()

	if !pipeRejectsRemoteOn(t, client, server) {
		t.Fatal("user-pipe create must set PIPE_REJECT_REMOTE_CLIENTS")
	}
}

func TestListenPipeFirstInstanceFailsIfNameTaken(t *testing.T) {
	name := fmt.Sprintf(`\\.\pipe\winunitd-first-%d-%d`, os.Getpid(), time.Now().UnixNano())
	lis, err := ListenPipe(name)
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()

	_, err = ListenPipe(name)
	if err == nil {
		t.Fatal("second ListenPipe on the same name must fail")
	}
	if !isPipeNameTaken(err) && !strings.Contains(strings.ToLower(err.Error()), "already taken") &&
		!strings.Contains(strings.ToLower(err.Error()), "already exists") {
		t.Fatalf("second listen error = %v, want first-instance / already taken", err)
	}
	if !strings.Contains(err.Error(), "already taken") {
		t.Fatalf("error should say the name is taken: %v", err)
	}
	if !strings.Contains(err.Error(), name) {
		t.Fatalf("error should name the pipe: %v", err)
	}
}

func TestListenPipeSDDLFirstInstanceFailsIfNameTaken(t *testing.T) {
	sid, err := CurrentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	sddl, err := UserPipeSDDL(sid)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf(`\\.\pipe\winunitd-user-first-%d-%d`, os.Getpid(), time.Now().UnixNano())
	lis, err := ListenPipeSDDL(name, sddl)
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()

	_, err = ListenPipeSDDL(name, sddl)
	if err == nil {
		t.Fatal("second ListenPipeSDDL on the same name must fail")
	}
	if !strings.Contains(err.Error(), "already taken") && !isPipeNameTaken(err) {
		t.Fatalf("second listen error = %v, want first-instance / already taken", err)
	}
}

// Closing a listener must end it, also when a client connects and leaves at the
// same moment. Up to go-winio 0.6.2 the error of that connection could hide the
// close; Close and Accept then waited forever. The moment is hard to hit, so
// this takes many rounds on several listeners.
func TestListenerCloseDuringConnect(t *testing.T) {
	sid, err := CurrentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	sddl, err := UserPipeSDDL(sid)
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	for w := range 8 {
		workers.Go(func() {
			for i := range 1500 {
				name := fmt.Sprintf(`\\.\pipe\winunitd-close-%d-%d-%d`, os.Getpid(), w, i)
				if err := closeDuringConnect(name, sddl, time.Duration(i%50)*4*time.Microsecond); err != nil {
					t.Errorf("round %d: %v", i, err)
					return
				}
			}
		})
	}
	workers.Wait()
}

func closeDuringConnect(name, sddl string, delay time.Duration) error {
	lis, err := ListenPipeSDDL(name, sddl)
	if err != nil {
		return err
	}
	accepted := make(chan error, 1)
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				accepted <- err
				return
			}
			_ = c.Close()
		}
	}()
	dialed := make(chan struct{})
	go func() {
		defer close(dialed)
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		if c, err := DialPipe(ctx, name); err == nil {
			_ = c.Close()
		}
	}()
	// A sleep is too coarse to move the close across the connection.
	for start := time.Now(); time.Since(start) < delay; {
	}
	closed := make(chan error, 1)
	go func() { closed <- lis.Close() }()
	timeout := time.After(5 * time.Second)
	select {
	case err := <-closed:
		if err != nil {
			return fmt.Errorf("close: %w", err)
		}
	case <-timeout:
		return errors.New("Close did not return")
	}
	select {
	case err := <-accepted:
		if !errors.Is(err, net.ErrClosed) {
			return fmt.Errorf("accept after close = %v, want %v", err, net.ErrClosed)
		}
	case <-timeout:
		return errors.New("Accept did not return")
	}
	<-dialed
	return nil
}
func TestControlDaemonIdentityRejectsRestrictedToken(t *testing.T) {
	requireNonSystemTokenFixture(t)
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY, &tok); err != nil {
		t.Fatal(err)
	}
	defer tok.Close()

	adminSID, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	restricted, err := createRestrictedToken(tok, []windows.SIDAndAttributes{{Sid: adminSID}})
	if err != nil {
		t.Fatal(err)
	}
	defer restricted.Close()

	ok, got, err := controlDaemonIdentity(restricted)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatalf("restricted (non-admin) token must not be a control daemon identity; owner=%s", got)
	}
}

func TestControlDaemonIdentityAcceptsCurrentProcess(t *testing.T) {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE, &tok); err != nil {
		t.Fatal(err)
	}
	defer tok.Close()

	ok, got, err := controlDaemonIdentity(tok)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Skipf("current process is not LocalSystem or Administrators (owner=%s); CI runners are", got)
	}
}

func TestClientRejectsMismatchedServerOwner(t *testing.T) {
	requireElevatedControlPipe(t)
	name := fmt.Sprintf(`\\.\pipe\winunitd-owner-%d-%d`, os.Getpid(), time.Now().UnixNano())
	lis, client, server := listenDialKeep(t, func() (net.Listener, error) {
		return ListenPipe(name)
	}, name)
	defer lis.Close()
	defer client.Close()
	defer server.Close()

	err := verifyUserServerOwner(client, "S-1-5-21-1-2-3-1001")
	if err == nil {
		t.Fatal("mismatched server-owner SID must refuse")
	}
	if !strings.Contains(err.Error(), "possible squat") && !strings.Contains(err.Error(), "user-manager identity") {
		t.Fatalf("reject error = %v, want squat / identity mismatch", err)
	}

	// Keep accepting: an instance must be waiting for the refused dial to
	// connect at all, and the ordinary dial below needs the next one.
	conns := make(chan net.Conn, 4)
	go func() {
		defer close(conns)
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			conns <- c
		}
	}()
	t.Cleanup(func() {
		_ = lis.Close()
		for c := range conns {
			_ = c.Close()
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	refused, err := dialVerified(ctx, name, func(c net.Conn) error {
		return verifyUserServerOwner(c, "S-1-5-21-1-2-3-1001")
	})
	if refused != nil {
		_ = refused.Close()
		t.Fatal("mismatch must close the connection; no RPC path")
	}
	// The refusal must come from the owner check on a connected pipe, not
	// from a failed dial.
	if err == nil || (!strings.Contains(err.Error(), "possible squat") && !strings.Contains(err.Error(), "user-manager identity")) {
		t.Fatalf("dialVerified error = %v, want the owner-mismatch refusal", err)
	}

	// go-winio discards a client that closes before the server's
	// ConnectNamedPipe (ERROR_NO_DATA), so the refused connection may never
	// be accepted (#283). The listener must still serve an ordinary client,
	// and an accepted refused connection must carry no bytes.
	next, err := DialPipe(ctx, name)
	if err != nil {
		t.Fatalf("dial after the refused dial: %v", err)
	}
	defer next.Close()
	if err := awaitOrdinaryAfterRefusal(conns, next, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestClientAcceptsMatchingUserServerOwner(t *testing.T) {
	sid, err := CurrentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	sddl, err := UserPipeSDDL(sid)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf(`\\.\pipe\winunitd-owner-ok-%d-%d`, os.Getpid(), time.Now().UnixNano())
	lis, client, server := listenDialKeep(t, func() (net.Listener, error) {
		return ListenPipeSDDL(name, sddl)
	}, name)
	defer lis.Close()
	defer client.Close()
	defer server.Close()

	if err := verifyUserServerOwner(client, sid); err != nil {
		t.Fatal(err)
	}
}

// An administrator may not open the process of another user's manager. Then,
// and only then, the owner of the pipe decides.
func TestClientChecksThePipeOwnerWhenTheServerIsClosedToIt(t *testing.T) {
	sid, err := CurrentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf(`\\.\pipe\winunitd-owner-denied-%d-%d`, os.Getpid(), time.Now().UnixNano())
	lis, client, server := listenDialKeep(t, func() (net.Listener, error) {
		return listenUserPipe(name, sid)
	}, name)
	defer lis.Close()
	defer client.Close()
	defer server.Close()

	refuse := func(cause error) func(net.Conn, uint32) (windows.Token, error) {
		return func(net.Conn, uint32) (windows.Token, error) {
			return 0, fmt.Errorf("open server process 42: %w", cause)
		}
	}
	denied := refuse(windows.ERROR_ACCESS_DENIED)
	if err := verifyUserServer(client, sid, denied); err != nil {
		t.Fatalf("the user's own pipe: %v", err)
	}
	for _, other := range []string{"S-1-5-21-1-2-3-1001", "S-1-5-18", "S-1-5-32-544"} {
		if err := verifyUserServer(client, other, denied); err == nil || !strings.Contains(err.Error(), "possible squat") || !strings.Contains(err.Error(), "open server process 42") {
			t.Fatalf("a pipe that %s does not own: %v", other, err)
		}
	}
	if err := verifyUserServer(client, sid, refuse(windows.ERROR_INVALID_PARAMETER)); !errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		t.Fatalf("a server that is gone: %v", err)
	}
}

func TestClientAcceptsControlServerOwner(t *testing.T) {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE, &tok); err != nil {
		t.Fatal(err)
	}
	defer tok.Close()
	ok, got, err := controlDaemonIdentity(tok)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Skipf("current process is not LocalSystem or Administrators (owner=%s)", got)
	}

	name := fmt.Sprintf(`\\.\pipe\winunitd-ctrl-owner-%d-%d`, os.Getpid(), time.Now().UnixNano())
	lis, client, server := listenDialKeep(t, func() (net.Listener, error) {
		return ListenPipe(name)
	}, name)
	defer lis.Close()
	defer client.Close()
	defer server.Close()

	if err := verifyControlServerOwner(client); err != nil {
		t.Fatal(err)
	}
}

const filePipeLocalInformation = 24

type filePipeLocalInfo struct {
	NamedPipeType          uint32
	NamedPipeConfiguration uint32
	MaximumInstances       uint32
	CurrentInstances       uint32
	InboundQuota           uint32
	ReadDataAvailable      uint32
	OutboundQuota          uint32
	WriteQuotaAvailable    uint32
	NamedPipeState         uint32
	NamedPipeEnd           uint32
}

type ioStatusBlock struct {
	Status, Information uintptr
}

var procNtQueryInformationFile = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtQueryInformationFile")

func pipeRejectsRemoteOn(t *testing.T, client, server net.Conn) bool {
	t.Helper()
	for _, c := range []net.Conn{client, server} {
		h, ok := connHandle(c)
		if !ok {
			continue
		}
		if pipeRejectsRemoteClients(t, h) {
			return true
		}
	}
	return false
}

func pipeRejectsRemoteClients(t *testing.T, h windows.Handle) bool {
	t.Helper()
	var state uint32
	if err := windows.GetNamedPipeHandleState(h, &state, nil, nil, nil, nil, 0); err == nil {
		if state&windows.PIPE_REJECT_REMOTE_CLIENTS != 0 {
			return true
		}
	}
	var iosb ioStatusBlock
	var info filePipeLocalInfo
	r, _, _ := procNtQueryInformationFile.Call(
		uintptr(h),
		uintptr(unsafe.Pointer(&iosb)),
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
		filePipeLocalInformation,
	)
	if r != 0 {
		t.Logf("NtQueryInformationFile FilePipeLocalInformation: NTSTATUS 0x%x", r)
		return false
	}
	t.Logf("NamedPipeType=0x%x", info.NamedPipeType)
	return info.NamedPipeType&windows.FILE_PIPE_REJECT_REMOTE_CLIENTS != 0
}

func listenDialKeep(t *testing.T, listen func() (net.Listener, error), name string) (net.Listener, net.Conn, net.Conn) {
	t.Helper()
	lis, err := listen()
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan net.Conn, 1)
	errc := make(chan error, 1)
	go func() {
		c, err := lis.Accept()
		if err != nil {
			errc <- err
			return
		}
		got <- c
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := DialPipe(ctx, name)
	if err != nil {
		lis.Close()
		t.Fatalf("dial: %v", err)
	}
	select {
	case srv := <-got:
		return lis, client, srv
	case err := <-errc:
		_ = client.Close()
		lis.Close()
		t.Fatal(err)
		return nil, nil, nil
	case <-time.After(5 * time.Second):
		_ = client.Close()
		lis.Close()
		t.Fatal("accept timed out")
		return nil, nil, nil
	}
}
