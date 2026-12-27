//go:build windows

package protocol

import (
	"errors"
	"fmt"
	"net"
	"unsafe"

	"golang.org/x/sys/windows"
)

// verifyControlServerOwner refuses a system-pipe connection whose server
// process is not the documented system-manager identity: LocalSystem
// (token owner or user SID S-1-5-18) or Administrators (token owner
// S-1-5-32-544, or CheckTokenMembership). A lower-privileged squat is
// closed; no RPC is sent.
func verifyControlServerOwner(conn net.Conn) error {
	tok, err := namedPipeServerToken(conn, windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE)
	if err != nil {
		return fmt.Errorf("control pipe server identity: %w", err)
	}
	defer tok.Close()
	ok, got, err := controlDaemonIdentity(tok)
	if err != nil {
		return fmt.Errorf("control pipe server identity: %w", err)
	}
	if !ok {
		return fmt.Errorf("refusing control pipe: server owner SID %s is not LocalSystem or Administrators (possible squat)", got)
	}
	return nil
}

// verifyUserServerOwner refuses a user-pipe connection whose server is not
// ownerSID (the user-manager identity for that pipe). A squat by any other
// account is closed; no RPC is sent.
func verifyUserServerOwner(conn net.Conn, ownerSID string) error {
	return verifyUserServer(conn, ownerSID, namedPipeServerToken)
}

func verifyUserServer(conn net.Conn, ownerSID string, openToken func(net.Conn, uint32) (windows.Token, error)) error {
	tok, err := openToken(conn, windows.TOKEN_QUERY)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		// Windows lets the user and SYSTEM open the process of a user manager,
		// but not another administrator. The owner of the pipe proves as much:
		// naming someone else as owner takes administrator rights.
		owner, ownerErr := pipeOwner(conn)
		if ownerErr != nil {
			return fmt.Errorf("user pipe server identity: %w; pipe owner: %w", err, ownerErr)
		}
		if !sidEqual(owner, ownerSID) {
			return fmt.Errorf("refusing user pipe: its owner %s is not the user-manager identity %s (possible squat), and its server could not be checked: %w", owner, ownerSID, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("user pipe server identity: %w", err)
	}
	defer tok.Close()
	tu, err := tok.GetTokenUser()
	if err != nil {
		return fmt.Errorf("user pipe server identity: %w", err)
	}
	got := tu.User.Sid.String()
	if !sidEqual(got, ownerSID) {
		return fmt.Errorf("refusing user pipe: server process SID %s is not the user-manager identity %s (possible squat)", got, ownerSID)
	}
	return nil
}

// VerifyUserLevelServer refuses a connection to the pipe of one level of an
// account whose server is not that account's process, or does not have the
// rights of that level: a limited process that took the name must not pass for
// a manager with full rights. recorded says whether the service recorded the
// running manager with full rights; it is asked only where this caller cannot
// know, and its error is returned as it is.
func VerifyUserLevelServer(conn net.Conn, sid string, level Level, recorded func() (bool, error)) error {
	return verifyUserLevelServer(conn, sid, level, recorded, namedPipeServerPeer, accountIsAdministrator)
}

func verifyUserLevelServer(conn net.Conn, sid string, level Level, recorded func() (bool, error),
	serverPeer func(net.Conn, string) (Peer, error), isAdministrator func(string) (known, administrator bool, err error)) error {
	var full bool // the level has full rights
	var err error
	switch level {
	case LevelSession:
		// A session manager has the rights of its session, whatever they are.
		return verifyUserServerOwner(conn, sid)
	case LevelSessionAdmin:
		full = true
	default:
		var known bool
		known, full, err = isAdministrator(sid)
		if err != nil {
			return fmt.Errorf("caller identity: %w", err)
		}
		if !known {
			if full, err = recorded(); err != nil {
				return err
			}
		}
	}
	server, err := serverPeer(conn, sid)
	switch {
	case err != nil && full:
		return fmt.Errorf("refusing user pipe: the %s level of this account has full rights, and those of the server could not be checked: %w", level, err)
	case err != nil:
		return verifyUserServerOwner(conn, sid)
	case !server.Owner:
		return fmt.Errorf("refusing user pipe: server process SID %s is not the user-manager identity %s (possible squat)", server.SID, sid)
	case server.Administrator != full:
		return fmt.Errorf("refusing user pipe: full rights of the server: %t, of the %s level of this account: %t (possible squat)", server.Administrator, level, full)
	}
	return nil
}

// namedPipeServerPeer is the identity of the process that serves conn, Owner
// when it runs as sid.
func namedPipeServerPeer(conn net.Conn, sid string) (Peer, error) {
	tok, err := namedPipeServerToken(conn, windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE)
	if err != nil {
		return Peer{}, err
	}
	defer tok.Close()
	return peerFromToken(tok, sid)
}

// accountIsAdministrator reports from the token of this process whether the
// account sid is an administrator, known only when it is the account of this
// process. Administrators is in the token of a limited process too, for deny
// only: that account's background manager also has full rights.
func accountIsAdministrator(sid string) (known, administrator bool, err error) {
	tok := windows.GetCurrentProcessToken()
	user, err := tok.GetTokenUser()
	if err != nil {
		return false, false, err
	}
	if !sidEqual(user.User.Sid.String(), sid) {
		return false, false, nil
	}
	groups, err := tok.GetTokenGroups()
	if err != nil {
		return false, false, err
	}
	for _, group := range groups.AllGroups() {
		if group.Sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
			return true, true, nil
		}
	}
	return true, false, nil
}

// pipeOwner is the owner of the pipe that conn has open.
func pipeOwner(conn net.Conn) (string, error) {
	h, ok := connHandle(conn)
	if !ok {
		return "", fmt.Errorf("connection is not a named pipe")
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return "", err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return "", err
	}
	if owner == nil {
		return "", fmt.Errorf("the pipe has no owner")
	}
	return owner.String(), nil
}

func namedPipeServerToken(conn net.Conn, access uint32) (windows.Token, error) {
	if conn == nil {
		return 0, fmt.Errorf("nil connection")
	}
	h, ok := connHandle(conn)
	if !ok {
		return 0, fmt.Errorf("connection is not a named pipe")
	}
	var pid uint32
	if err := windows.GetNamedPipeServerProcessId(h, &pid); err != nil {
		return 0, fmt.Errorf("find the server process: %w", err)
	}
	if pid == 0 {
		return 0, fmt.Errorf("named pipe server pid is 0")
	}
	proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, fmt.Errorf("open server process %d: %w", pid, err)
	}
	defer windows.CloseHandle(proc)

	var tok windows.Token
	if err := windows.OpenProcessToken(proc, access, &tok); err != nil {
		return 0, fmt.Errorf("open the token of server process %d: %w", pid, err)
	}
	return tok, nil
}

func controlDaemonIdentity(tok windows.Token) (ok bool, owner string, err error) {
	ownerSID, err := tokenOwnerSID(tok)
	if err != nil {
		return false, "", err
	}
	owner = ownerSID.String()

	sysSID, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return false, owner, err
	}
	adminSID, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return false, owner, err
	}
	if ownerSID.Equals(sysSID) || ownerSID.Equals(adminSID) {
		return true, owner, nil
	}

	tu, err := tok.GetTokenUser()
	if err != nil {
		return false, owner, err
	}
	if tu.User.Sid.Equals(sysSID) {
		return true, owner, nil
	}

	imp, err := duplicateImpersonation(tok)
	if err != nil {
		return false, owner, err
	}
	defer imp.Close()
	isAdmin, err := imp.IsMember(adminSID)
	if err != nil {
		return false, owner, err
	}
	return isAdmin, owner, nil
}

// tokenOwner is TOKEN_OWNER { PSID Owner }. Same shape as
// golang.org/x/sys/windows.Tokenuser: cast the GetTokenInformation
// buffer, then read the SID pointer. Do not reconstruct the pointer
// from a uintptr (checkptr).
type tokenOwner struct {
	Owner *windows.SID
}

func tokenOwnerSID(tok windows.Token) (*windows.SID, error) {
	n := uint32(256)
	for {
		buf := make([]byte, n)
		err := windows.GetTokenInformation(tok, windows.TokenOwner, &buf[0], uint32(len(buf)), &n)
		if err == nil {
			owner := (*tokenOwner)(unsafe.Pointer(&buf[0])).Owner
			if owner == nil {
				return nil, fmt.Errorf("token owner SID is nil")
			}
			return owner.Copy()
		}
		if err != windows.ERROR_INSUFFICIENT_BUFFER {
			return nil, err
		}
		if n <= uint32(len(buf)) {
			return nil, err
		}
	}
}
