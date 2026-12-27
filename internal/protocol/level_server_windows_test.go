//go:build windows

package protocol

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// The server of a level's pipe must be the account's process with the rights
// of that level. This process serves the pipe; the identity of the server and
// the account of the caller are given.
func TestVerifyUserLevelServer(t *testing.T) {
	sid, err := CurrentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf(`\\.\pipe\winunitd-level-server-%d-%d`, os.Getpid(), time.Now().UnixNano())
	lis, client, server := listenDialKeep(t, func() (net.Listener, error) { return listenUserPipe(name, sid) }, name)
	defer lis.Close()
	defer client.Close()
	defer server.Close()

	full := Peer{SID: sid, Owner: true, Administrator: true}
	limited := Peer{SID: sid, Owner: true}
	stranger := Peer{SID: "S-1-5-21-1-2-3-1001", Administrator: true}
	unread := errors.New("the token is closed to this caller")
	denied := fmt.Errorf("open server process 42: %w", windows.ERROR_ACCESS_DENIED)
	protected, err := ProtectedUserPipeSDDL(sid)
	if err != nil {
		t.Fatal(err)
	}
	unknown := errors.New("the service recorded nothing")
	const own, ownAdministrator, other = "own", "own administrator", "other"

	for _, tc := range []struct {
		name     string
		level    Level
		caller   string // whose account sid is to the caller
		recorded any    // what the service recorded: a bool or an error
		server   Peer
		tokenErr error
		pipe     string // the pipe's descriptor; empty for that of the real one
		want     string // part of the refusal; empty accepts
	}{
		{name: "full rights", level: LevelSessionAdmin, caller: ownAdministrator, server: full},
		{name: "a limited impostor", level: LevelSessionAdmin, caller: ownAdministrator, server: limited, want: "possible squat"},
		{name: "another account", level: LevelSessionAdmin, caller: other, server: stranger, want: "possible squat"},
		{name: "unreadable token", level: LevelSessionAdmin, caller: other, tokenErr: unread, want: unread.Error()},

		{name: "a closed server with a protected pipe", level: LevelSessionAdmin, caller: other, tokenErr: denied, pipe: protected},
		{name: "a closed server without the label", level: LevelSessionAdmin, caller: other, tokenErr: denied, want: "high mandatory label"},
		{name: "a closed server with a medium label", level: LevelSessionAdmin, caller: other, tokenErr: denied, pipe: "O:" + sid + "S:(ML;;NW;;;ME)", want: "high mandatory label"},
		{name: "a closed server with another owner", level: LevelSessionAdmin, caller: other, tokenErr: denied, pipe: "O:BAS:(ML;;NW;;;HI)", want: "possible squat"},

		{name: "an administrator's own", level: LevelBackground, caller: ownAdministrator, server: full},
		{name: "a limited impostor", level: LevelBackground, caller: ownAdministrator, server: limited, want: "possible squat"},
		{name: "a standard user's own", level: LevelBackground, caller: own, server: limited},
		{name: "a standard user's from an administrator", level: LevelBackground, caller: other, recorded: false, server: limited},
		{name: "a standard user's with an unreadable token", level: LevelBackground, caller: other, recorded: false, tokenErr: unread},
		{name: "another administrator's", level: LevelBackground, caller: other, recorded: true, server: full},
		{name: "a limited impostor of another administrator", level: LevelBackground, caller: other, recorded: true, server: limited, want: "possible squat"},
		{name: "another administrator's with an unreadable token", level: LevelBackground, caller: other, recorded: true, tokenErr: unread, want: unread.Error()},
		{name: "another administrator's closed server", level: LevelBackground, caller: other, recorded: true, tokenErr: denied, pipe: protected},
		{name: "other rights than recorded", level: LevelBackground, caller: other, recorded: false, server: full, want: "possible squat"},
		{name: "nothing recorded", level: LevelBackground, caller: other, recorded: unknown, server: full, want: unknown.Error()},
	} {
		t.Run(string(tc.level)+"/"+tc.name, func(t *testing.T) {
			recorded := func() (bool, error) {
				switch v := tc.recorded.(type) {
				case bool:
					return v, nil
				case error:
					return false, v
				}
				t.Error("asked for the recorded rights of the caller's own account")
				return false, nil
			}
			err := verifyUserLevelServer(client, sid, tc.level, recorded,
				func(net.Conn, string) (Peer, error) { return tc.server, tc.tokenErr },
				func(conn net.Conn) (*windows.SECURITY_DESCRIPTOR, error) {
					if tc.pipe != "" {
						return windows.SecurityDescriptorFromString(tc.pipe)
					}
					return pipeSecurity(conn)
				},
				func(string) (bool, bool, error) { return tc.caller != other, tc.caller == ownAdministrator, nil })
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// The same check on the real tokens: this process is the account's manager
// and its client.
func TestVerifyUserLevelServerReadsTheToken(t *testing.T) {
	sid, err := CurrentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf(`\\.\pipe\winunitd-level-token-%d-%d`, os.Getpid(), time.Now().UnixNano())
	lis, client, server := listenDialKeep(t, func() (net.Listener, error) { return listenUserPipe(name, sid) }, name)
	defer lis.Close()
	defer client.Close()
	defer server.Close()
	unasked := func() (bool, error) { t.Error("asked for the recorded rights"); return false, nil }

	if err := VerifyUserLevelServer(client, sid, LevelSession, unasked); err != nil {
		t.Fatalf("session: %v", err)
	}
	enabled, err := windows.Token(0).IsMember(administratorsSID(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyUserLevelServer(client, sid, LevelSessionAdmin, unasked); (err == nil) != enabled {
		t.Fatalf("session-admin with Administrators enabled=%t: %v", enabled, err)
	}
	// A limited process of an administrator cannot have full rights itself, but
	// the background manager of its account does.
	known, administrator, err := accountIsAdministrator(sid)
	if err != nil || !known || enabled && !administrator {
		t.Fatalf("own account: known=%t administrator=%t err=%v", known, administrator, err)
	}
	if err := VerifyUserLevelServer(client, sid, LevelBackground, unasked); (err == nil) != (enabled == administrator) {
		t.Fatalf("background with Administrators enabled=%t, administrator=%t: %v", enabled, administrator, err)
	}
	if known, _, err := accountIsAdministrator("S-1-5-21-1-2-3-1001"); known || err != nil {
		t.Fatalf("another account: known=%t err=%v", known, err)
	}
}

// Dialling a level's pipe with DialPipe reports a refusal and an absent pipe as
// the client tells them apart.
func TestDialLevelPipeErrors(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	name := fmt.Sprintf(`\\.\pipe\winunitd-level-dial-%d-%d`, os.Getpid(), time.Now().UnixNano())
	if _, err := DialPipe(ctx, name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("absent pipe: %v", err)
	}
	lis, err := ListenPipeSDDL(name, "D:P(A;;GA;;;S-1-5-21-1-2-3-1001)")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	if _, err := DialPipe(ctx, name); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("closed pipe: %v", err)
	}
}

func administratorsSID(t *testing.T) *windows.SID {
	t.Helper()
	sid, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	return sid
}
