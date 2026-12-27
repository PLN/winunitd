package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/userlevel"
)

const (
	aliceSID = "S-1-5-21-1-2-3-1001"
	ownSID   = "S-1-5-21-1-2-3-1002"
)

// levelCLI may dial nothing but a level: every other pipe fails the test.
func levelCLI(t *testing.T, out, errb *bytes.Buffer) *cli {
	other := func(context.Context) (net.Conn, error) {
		t.Error("dialed a pipe that is not a level's")
		return nil, errors.New("wrong pipe")
	}
	return &cli{
		stdout: out, stderr: errb, dial: other, userDial: other,
		userSIDDial: func(ctx context.Context, _ string) (net.Conn, error) { return other(ctx) },
		currentSID:  func() (string, error) { return ownSID, nil },
		lookupSID: func(name string) (string, error) {
			if name != `EXAMPLE\alice` {
				return "", errors.New("no such user")
			}
			return aliceSID, nil
		},
	}
}

func TestLevelFlagDialsThatLevel(t *testing.T) {
	session, full := uint32(0), true
	for _, tc := range []struct {
		args []string
		sid  string
	}{
		{[]string{"--user", "--level=background", "status"}, ownSID},
		{[]string{"status", "--level=background", `--user=EXAMPLE\alice`}, aliceSID},
	} {
		var out, errb bytes.Buffer
		c := levelCLI(t, &out, &errb)
		var dialed []string
		c.levelDial = func(_ context.Context, sid string, level protocol.Level) (net.Conn, error) {
			dialed = append(dialed, sid+" "+string(level))
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				protocol.ServeConn(context.Background(), server, protocol.HandlerFunc(func(context.Context, string, json.RawMessage) (any, error) {
					return protocol.StatusResult{Machine: &protocol.MachineStatus{State: "running", Level: level, InstanceID: "5f0c",
						ManagerLogon: protocol.LevelLogonS4U, ManagerLogonSession: &session, FullRights: &full}}, nil
				}), protocol.AllowAdmin)
			}()
			return client, nil
		}
		if code := c.run(tc.args); code != 0 {
			t.Fatalf("%v: exit %d: %s", tc.args, code, errb.String())
		}
		if len(dialed) != 1 || dialed[0] != tc.sid+" background" {
			t.Fatalf("%v dialed %v", tc.args, dialed)
		}
		for _, line := range []string{"Level: background\n", "Logon: s4u logon\n", "Rights: full rights\n", "InstanceID: 5f0c\n"} {
			if !strings.Contains(out.String(), line) {
				t.Errorf("status lacks %q: %s", line, out.String())
			}
		}
	}
}

func TestLevelFlagUsage(t *testing.T) {
	for _, args := range [][]string{
		{"--level=session", "status"},
		{"--user", "--level", "session", "status"},
		{"--user", "--level=", "status"},
		{"--user", "--level=admin", "status"},
		{"--user", "--level=session", "--level=background", "status"},
		{"--user=alice", "levels"},
		{"levels", "alice", "bob"},
	} {
		var out, errb bytes.Buffer
		if code := levelCLI(t, &out, &errb).run(args); code != 2 || errb.Len() == 0 {
			t.Errorf("%v: exit %d stderr=%s", args, code, errb.String())
		}
	}
}

// Each outcome says what it is and what to do about it.
func TestLevelOutcomeMessages(t *testing.T) {
	for _, tc := range []struct {
		level protocol.Level
		err   error
		want  string
	}{
		{protocol.LevelBackground, userlevel.ErrLevelNotAllowed, "enable-linger"},
		{protocol.LevelSession, userlevel.ErrLevelNotAllowed, "user-admission.json"},
		{protocol.LevelSessionAdmin, userlevel.ErrLevelNotAllowed, "user-levels.json"},
		{protocol.LevelSession, userlevel.ErrNotSignedIn, "while the user is signed in"},
		{protocol.LevelSessionAdmin, userlevel.ErrNoSuchLevel, "is an administrator"},
		{protocol.LevelBackground, userlevel.ErrLevelNotRunning, "winctl levels"},
		{protocol.LevelBackground, userlevel.ErrCallerNotAllowed, "elevated terminal"},
		{protocol.LevelBackground, userlevel.ErrLevelsUnsupported, "update winunitd"},
		{protocol.LevelBackground, userlevel.ErrAvailabilityUnknown, "try again"},
	} {
		var out, errb bytes.Buffer
		c := levelCLI(t, &out, &errb)
		c.levelDial = func(context.Context, string, protocol.Level) (net.Conn, error) {
			return nil, &userlevel.LevelError{LevelState: userlevel.LevelState{Level: tc.level, Reason: "the recorded reason"}, Err: tc.err}
		}
		code := c.run([]string{"--user", "--level=" + string(tc.level), "list-units"})
		for _, part := range []string{string(tc.level), tc.err.Error(), "the recorded reason", tc.want} {
			if code != 1 || !strings.Contains(errb.String(), part) {
				t.Errorf("%v: exit %d, message lacks %q: %s", tc.err, code, part, errb.String())
			}
		}
	}
}

func TestLevelsCommand(t *testing.T) {
	full := true
	retry := time.Date(2026, 12, 27, 14, 3, 0, 0, time.Local)
	var asked []string
	var out, errb bytes.Buffer
	newCLI := func() *cli {
		out.Reset()
		errb.Reset()
		c := levelCLI(t, &out, &errb)
		c.levelStates = func(_ context.Context, sid string) ([]userlevel.LevelState, error) {
			asked = append(asked, sid)
			return []userlevel.LevelState{
				{Level: protocol.LevelBackground, State: protocol.LevelStateRunning, PID: 5092, Logon: protocol.LevelLogonSession, LogonSession: 2, FullRights: &full, InstanceID: "5f0c"},
				{Level: protocol.LevelSession, State: protocol.LevelStateStarting},
				{Level: protocol.LevelSessionAdmin, State: protocol.LevelStateWaiting, Code: protocol.LevelCodeLaunchFailed, Reason: "no memory", RetryAt: retry},
			}, nil
		}
		return c
	}
	if code := newCLI().run([]string{"levels"}); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	want := `LEVEL          STATE          DETAIL
background     running        pid 5092; logon of session 2; full rights; instance 5f0c
session        starting
session-admin  waiting        launch-failed: no memory; next try 2026-12-27 14:03:00
`
	if out.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", out.String(), want)
	}
	if code := newCLI().run([]string{"levels", `EXAMPLE\alice`}); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if strings.Join(asked, " ") != ownSID+" "+aliceSID {
		t.Fatalf("asked for %v", asked)
	}
	c := newCLI()
	c.levelStates = func(context.Context, string) ([]userlevel.LevelState, error) {
		return nil, userlevel.ErrLevelsUnsupported
	}
	if code := c.run([]string{"levels"}); code != 1 || !strings.Contains(errb.String(), "update winunitd") {
		t.Fatalf("older service: exit %d: %s", code, errb.String())
	}
}

func TestPrintStatusLevels(t *testing.T) {
	var out bytes.Buffer
	c := &cli{stdout: &out}
	c.printStatus(&protocol.StatusResult{Machine: &protocol.MachineStatus{State: "running", UserLevelsError: "not valid JSON",
		UserLevels: []protocol.AccountLevels{{SID: aliceSID, Levels: map[protocol.Level]protocol.LevelStatus{
			protocol.LevelSession:    {State: protocol.LevelStateNotSignedIn, Code: protocol.LevelCodeNoSession},
			protocol.LevelBackground: {State: protocol.LevelStateRunning, PID: 42},
		}}}}})
	c.printStatus(&protocol.StatusResult{Unit: &protocol.UnitStatus{Name: "app.service", Level: protocol.LevelSessionAdmin, InstanceID: "5f0c"}})
	for _, part := range []string{
		"  UserLevelsError: not valid JSON\n",
		"  Levels of " + aliceSID + ":\n          background: running; pid 42\n          session: not-signed-in; no-session\n",
		"      Level: session-admin\nInstanceID=5f0c\n",
	} {
		if !strings.Contains(out.String(), part) {
			t.Errorf("missing %q in %s", part, out.String())
		}
	}
}
