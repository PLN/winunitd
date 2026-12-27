//go:build windows

package runtime

import (
	"slices"
	"testing"

	"golang.org/x/sys/windows"
)

// Sign-ins and sign-outs are changes of a session's user. The session itself
// can exist before the one and after the other.
func TestSessionChangesFollowTheUser(t *testing.T) {
	const alice, bob = `EXAMPLE\alice`, `EXAMPLE\bob`
	in, out := SessionChange{SessionID: 1, Logon: true}, SessionChange{SessionID: 1}
	prev := map[uint32]string{}
	for _, step := range []struct {
		name  string
		state uint32
		user  string
		err   error
		want  []SessionChange
	}{
		{"sign-in screen", windows.WTSActive, "", nil, nil},
		{"connecting", windows.WTSConnected, alice, nil, nil},
		{"signed in", windows.WTSActive, alice, nil, []SessionChange{in}},
		{"disconnected", windows.WTSDisconnected, alice, nil, nil},
		{"reconnecting", windows.WTSConnectQuery, `example\Alice`, nil, nil},
		{"query failed", windows.WTSActive, "", windows.ERROR_NOT_ENOUGH_MEMORY, nil},
		{"another user", windows.WTSActive, bob, nil, []SessionChange{out, in}},
		{"signed out", windows.WTSActive, "", nil, []SessionChange{out}},
	} {
		now := sessionUsers(prev, []windows.WTS_SESSION_INFO{{SessionID: 1, State: step.state}},
			func(uint32) (string, error) { return step.user, step.err })
		if got := sessionChanges(prev, now); !slices.Equal(got, step.want) {
			t.Errorf("%s: changes %+v, want %+v", step.name, got, step.want)
		}
		prev = now
	}
	// A unit can have started on the logon of a user the watch never saw.
	for _, user := range []string{alice, ""} {
		if got := sessionChanges(map[uint32]string{1: user}, nil); !slices.Equal(got, []SessionChange{out}) {
			t.Errorf("session of user %q gone: changes %+v, want a sign-out", user, got)
		}
	}
}

func TestInteractiveSessionsSkipsSessionZeroShape(t *testing.T) {
	ids, err := InteractiveSessions()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if id == 0 {
			t.Fatal("session 0 must not be treated as interactive")
		}
	}
}

func TestSIDHasInteractiveSessionRejectsNonInteractiveSID(t *testing.T) {
	if SIDHasInteractiveSession("S-1-5-18") {
		t.Fatal("Local System must not report an interactive session")
	}
	if SIDHasInteractiveSession("") {
		t.Fatal("empty SID")
	}
}

// A session that reconnects is still there; its user decides.
func TestReconnectingSessionIsListed(t *testing.T) {
	got := userSessionIDs([]windows.WTS_SESSION_INFO{
		{SessionID: 1, State: windows.WTSActive},
		{SessionID: 2, State: windows.WTSConnectQuery},
		{SessionID: 3, State: windows.WTSDisconnected},
		{SessionID: 65536, State: windows.WTSListen},
	})
	if want := []uint32{1, 2, 3}; !slices.Equal(got, want) {
		t.Fatalf("sessions %v, want %v", got, want)
	}
}
