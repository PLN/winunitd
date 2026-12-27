//go:build windows

package runtime

import (
	"errors"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The tokens of sessions are primary tokens, which Windows does not answer for
// directly. For this process it answers without a token.
func TestTokenAdministratorsOfAPrimaryToken(t *testing.T) {
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	want, err := windows.Token(0).IsMember(admins)
	if err != nil {
		t.Fatal(err)
	}
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE, &tok); err != nil {
		t.Fatal(err)
	}
	defer tok.Close()
	if got, err := tokenAdministrators(winToken(tok)); err != nil || got != want {
		t.Fatalf("tokenAdministrators = %t, %v, want %t", got, err, want)
	}
}

// TestSYSTEMFullUserToken needs WINUNITD_TEST_ACCOUNT signed in to a session.
// An administrator gets a full token in that session, a standard user
// ErrNoFullRights.
func TestSYSTEMFullUserToken(t *testing.T) {
	_, _, sid := sessionAccountFixture(t)
	source, id, _, err := nativeSessionLogon.acquire(sid)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	administrator, err := tokenAdministrators(source.native)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := QueryFullUserToken(id, sid)
	if !administrator {
		if tok != nil || !errors.Is(err, ErrNoFullRights) {
			t.Fatalf("standard user: %v, %v", tok, err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer tok.Close()
	full, err := tokenAdministrators(tok.native)
	if err != nil || !full {
		t.Fatalf("Administrators enabled %t, %v", full, err)
	}
	var session, n uint32
	if err := windows.GetTokenInformation(handleOf(tok.native), windows.TokenSessionId, (*byte)(unsafe.Pointer(&session)), 4, &n); err != nil {
		t.Fatal(err)
	}
	if session != id || !strings.EqualFold(tok.Info.SID, sid) {
		t.Fatalf("token of %s in session %d, want %s in session %d", tok.Info.SID, session, sid, id)
	}
}
