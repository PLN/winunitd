package userlevel

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
)

const testSID = "S-1-5-21-1-2-3-1001"

// The outcomes, to check that an error matches one and no other.
var outcomes = map[string]error{
	"not allowed": ErrLevelNotAllowed, "not signed in": ErrNotSignedIn, "no such level": ErrNoSuchLevel, "not running": ErrLevelNotRunning,
	"caller": ErrCallerNotAllowed, "unsupported": ErrLevelsUnsupported, "unknown": ErrAvailabilityUnknown,
}

func checkOutcome(t *testing.T, err error, want string) {
	t.Helper()
	for name, outcome := range outcomes {
		if errors.Is(err, outcome) != (name == want) {
			t.Errorf("want outcome %q, got: %v", want, err)
			return
		}
	}
}

// fakeService runs as process 42 unless it says otherwise.
type fakeService struct {
	pid int
	err error
}

func (s fakeService) Running(pid int) (bool, error) { return pid == s.pid, s.err }

func capabilitiesOf(level protocol.Level, features ...string) *protocol.CapabilitiesResult {
	return &protocol.CapabilitiesResult{
		Product: "winunitd", Version: "0.7.0", Go: "go1.27.5", Platform: "windows/amd64", Scope: "user", Level: level,
		Protocol:       protocol.ProtocolCapabilities{Name: protocol.Name, Version: protocol.Version, Methods: []string{protocol.MethodCapabilities}},
		FormatVersions: []int{1}, Features: append([]string{}, features...), JobLimits: []string{},
		UserManagerModes: []string{}, ExperimentalUserManagerModes: []string{}, Directives: map[string][]string{},
	}
}

// serve is a manager with these capabilities; nil is one older than the query.
func serve(t *testing.T, capabilities *protocol.CapabilitiesResult, auth protocol.Authorizer) net.Conn {
	t.Helper()
	conn, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer server.Close()
		protocol.ServeConn(context.Background(), server, protocol.HandlerFunc(func(_ context.Context, method string, _ json.RawMessage) (any, error) {
			if method != protocol.MethodCapabilities || capabilities == nil {
				return nil, protocol.ErrMethodNotFound(method)
			}
			return capabilities, nil
		}), auth)
	}()
	t.Cleanup(func() { conn.Close(); <-done })
	return conn
}

func absent(name string) error { return &os.PathError{Op: "open", Path: name, Err: fs.ErrNotExist} }
func denied(name string) error { return &os.PathError{Op: "open", Path: name, Err: fs.ErrPermission} }

// testLocator reads prepared files in its own directory, and finds no manager.
func testLocator(t *testing.T) (*locator, string) {
	t.Helper()
	dir := t.TempDir()
	return &locator{
		stateDir:   func() (string, error) { return dir, nil },
		service:    fakeService{pid: 42},
		dialPipe:   func(_ context.Context, name string) (net.Conn, error) { return nil, absent(name) },
		verify:     func(net.Conn, string, protocol.Level, func() (bool, error)) error { return nil },
		dialSystem: func(context.Context) (net.Conn, error) { return nil, absent(protocol.DefaultPipeName) },
		dialUser: func(_ context.Context, sid string) (net.Conn, error) {
			return nil, absent(protocol.UserPipeName(sid))
		},
	}, dir
}

func putFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

const (
	explicitService  = `{"version":"0.7.0","pid":42,"started":"2026-12-27T14:00:00+01:00","sessionAdmission":"explicit"}`
	unitFilesService = `{"version":"0.7.0","pid":42,"started":"2026-12-27T14:00:00+01:00","sessionAdmission":"unit-files"}`
)

// accountWith is an account file whose session level is status.
func accountWith(status string) string {
	return `{"sid":"` + testSID + `","written":"2026-12-27T14:02:11+01:00","levels":{
		"background":{"state":"not-allowed","code":"no-grant"},"session":` + status + `,"session-admin":{"state":"not-allowed","code":"no-grant"}}}`
}

// Each row of the outcome table, for a dial of the session level that finds no
// manager. Nothing of an outcome may come from another row.
func TestOutcomes(t *testing.T) {
	running := accountWith(`{"state":"running","instanceId":"5f0c","pid":7}`)
	notAllowed := accountWith(`{"state":"not-allowed","code":"no-grant"}`)
	older := func(t *testing.T) net.Conn { return serve(t, capabilitiesOf(""), protocol.AllowAdmin) }
	for _, tc := range []struct {
		name             string
		service, account string // file contents; empty is no file
		set              func(*testing.T, *locator)
		level            protocol.Level
		want             string
		state, code      string
		statesFail       bool // UserLevels has the same outcome, not a state
	}{
		{name: "pipe refuses the caller", service: explicitService, account: running, want: "caller", set: func(_ *testing.T, l *locator) {
			l.dialPipe = func(_ context.Context, name string) (net.Conn, error) { return nil, denied(name) }
		}},
		{name: "manager refuses the caller", service: explicitService, account: running, want: "caller", set: func(t *testing.T, l *locator) {
			l.dialPipe = func(context.Context, string) (net.Conn, error) {
				return serve(t, capabilitiesOf(protocol.LevelSession, protocol.FeatureUserLevels), protocol.DenyAll), nil
			}
		}},

		{name: "system endpoint without levels", want: "unsupported", statesFail: true, set: func(t *testing.T, l *locator) {
			l.dialSystem = func(context.Context) (net.Conn, error) { return older(t), nil }
		}},
		{name: "system endpoint without capabilities", want: "unsupported", statesFail: true, set: func(t *testing.T, l *locator) {
			l.dialSystem = func(context.Context) (net.Conn, error) { return serve(t, nil, protocol.AllowAdmin), nil }
		}},
		{name: "own manager without levels", want: "unsupported", statesFail: true, set: func(t *testing.T, l *locator) {
			l.dialSystem = func(context.Context) (net.Conn, error) { return nil, denied(protocol.DefaultPipeName) }
			l.dialUser = func(context.Context, string) (net.Conn, error) { return older(t), nil }
		}},
		{name: "older service after a newer one", service: explicitService, account: notAllowed, want: "unsupported", statesFail: true, set: func(t *testing.T, l *locator) {
			l.service = fakeService{pid: 43}
			l.dialSystem = func(context.Context) (net.Conn, error) { return older(t), nil }
		}},
		{name: "older service, caller cannot ask Windows", service: explicitService, want: "unsupported", statesFail: true, set: func(t *testing.T, l *locator) {
			l.service = fakeService{err: fs.ErrPermission}
			l.dialUser = func(context.Context, string) (net.Conn, error) { return older(t), nil }
		}},
		{name: "older manager beside a service with levels", want: "unknown", statesFail: true, set: func(t *testing.T, l *locator) {
			l.dialSystem = func(context.Context) (net.Conn, error) {
				return serve(t, capabilitiesOf("", protocol.FeatureUserLevels), protocol.AllowAdmin), nil
			}
			l.dialUser = func(context.Context, string) (net.Conn, error) { return older(t), nil }
		}},

		{name: "nothing there", want: "unknown", statesFail: true},
		{name: "service still starting", account: notAllowed, want: "unknown", statesFail: true, set: func(t *testing.T, l *locator) {
			l.dialSystem = func(context.Context) (net.Conn, error) {
				return serve(t, capabilitiesOf("", protocol.FeatureUserLevels), protocol.AllowAdmin), nil
			}
		}},
		{name: "files of a service that is gone", service: explicitService, account: notAllowed, want: "unknown", statesFail: true, set: func(_ *testing.T, l *locator) {
			l.service = fakeService{pid: 43}
		}},
		{name: "service.json of a service that is gone", service: unitFilesService, want: "unknown", statesFail: true, set: func(_ *testing.T, l *locator) {
			l.service = fakeService{}
		}},
		{name: "caller cannot ask Windows", service: explicitService, account: notAllowed, want: "unknown", statesFail: true, set: func(_ *testing.T, l *locator) {
			l.service = fakeService{pid: 42, err: fs.ErrPermission}
		}},
		{name: "damaged account file", service: explicitService, account: `{"sid":`, want: "unknown", statesFail: true},
		{name: "file of another account", service: explicitService, account: strings.Replace(notAllowed, testSID, otherSID, 1), want: "unknown", statesFail: true},

		{name: "not signed in", service: explicitService, account: accountWith(`{"state":"not-signed-in","code":"no-session"}`), want: "not signed in", state: "not-signed-in", code: "no-session"},
		{name: "unseen account, unit files admit", service: unitFilesService, want: "not signed in", state: "not-signed-in", code: "no-session"},

		{name: "not allowed", service: explicitService, account: notAllowed, want: "not allowed", state: "not-allowed", code: "no-grant"},
		{name: "unseen account", service: explicitService, want: "not allowed", state: "not-allowed", code: "no-grant"},
		{name: "unseen account, other level", service: unitFilesService, level: protocol.LevelBackground, want: "not allowed", state: "not-allowed", code: "no-grant"},

		{name: "unavailable", service: explicitService, account: accountWith(`{"state":"unavailable","code":"no-full-rights"}`), want: "no such level", state: "unavailable", code: "no-full-rights"},

		{name: "starting", service: explicitService, account: accountWith(`{"state":"starting"}`), want: "not running", state: "starting"},
		{name: "stopping", service: explicitService, account: accountWith(`{"state":"stopping","code":"cleanup-pending"}`), want: "not running", state: "stopping", code: "cleanup-pending"},
		{name: "waiting", service: explicitService, account: accountWith(`{"state":"waiting","code":"crashed"}`), want: "not running", state: "waiting", code: "crashed"},

		{name: "running, no pipe", service: explicitService, account: running, want: "unknown", state: "running"},
		{name: "running, an impostor", service: explicitService, account: running, want: "unknown", state: "running", set: func(t *testing.T, l *locator) {
			l.dialPipe = func(context.Context, string) (net.Conn, error) {
				return serve(t, capabilitiesOf(protocol.LevelSession, protocol.FeatureUserLevels), protocol.AllowOwner), nil
			}
			l.verify = func(net.Conn, string, protocol.Level, func() (bool, error)) error {
				return errors.New("possible squat")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, dir := testLocator(t)
			if tc.service != "" {
				putFile(t, dir, serviceFileName, tc.service)
			}
			if tc.account != "" {
				putFile(t, dir, testSID+".json", tc.account)
			}
			if tc.set != nil {
				tc.set(t, l)
			}
			level := tc.level
			if level == "" {
				level = protocol.LevelSession
			}
			conn, err := l.dial(t.Context(), testSID, level)
			if conn != nil {
				t.Fatal("connected")
			}
			checkOutcome(t, err, tc.want)
			var state *LevelError
			if !errors.As(err, &state) || state.Level != level || state.State != tc.state || state.Code != tc.code {
				t.Errorf("fields: %+v", state)
			}

			states, err := l.states(t.Context(), testSID)
			if tc.statesFail {
				checkOutcome(t, err, tc.want)
				return
			}
			if err != nil || len(states) != 3 {
				t.Fatalf("states: %+v %v", states, err)
			}
			for i, s := range states {
				if s.Level != protocol.Levels[i] || s.State == "" {
					t.Errorf("state %d: %+v", i, s)
				}
			}
			if got := pick(states, level); tc.state != "" && (got.State != tc.state || got.Code != tc.code) {
				t.Errorf("state: %+v", got)
			}
		})
	}
}

// Whoever may not read an account's file learns that first, also from a
// machine whose service is gone.
func TestCallerMayNotReadTheState(t *testing.T) {
	l, dir := testLocator(t)
	l.service = fakeService{}
	closeFile(t, dir, testSID+".json")
	_, err := l.dial(t.Context(), testSID, protocol.LevelSession)
	checkOutcome(t, err, "caller")
	_, err = l.states(t.Context(), testSID)
	checkOutcome(t, err, "caller")
}

// A caller that gave up learns that, not what the files say.
func TestCanceledCallHasNoOtherOutcome(t *testing.T) {
	l, dir := testLocator(t)
	putFile(t, dir, serviceFileName, explicitService)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := l.dial(ctx, testSID, protocol.LevelSession)
	checkOutcome(t, err, "unknown")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("dial: %v", err)
	}
	if _, err := l.states(ctx, testSID); !errors.Is(err, context.Canceled) {
		t.Errorf("states: %v", err)
	}
}

func TestLevelErrorHasTheState(t *testing.T) {
	l, dir := testLocator(t)
	putFile(t, dir, serviceFileName, explicitService)
	putFile(t, dir, testSID+".json", accountWith(`{"state":"waiting","code":"launch-failed","reason":"no memory","retryAt":"2026-12-27T14:03:00+01:00",
		"instanceId":"5f0c","pid":7,"logon":"session","logonSession":3,"fullRights":false}`))
	_, err := l.dial(t.Context(), testSID, protocol.LevelSession)
	var state *LevelError
	if !errors.As(err, &state) {
		t.Fatal(err)
	}
	retry := time.Date(2026, 12, 27, 13, 3, 0, 0, time.UTC)
	if state.Code != "launch-failed" || state.Reason != "no memory" || !state.RetryAt.Equal(retry) || state.InstanceID != "5f0c" ||
		state.PID != 7 || state.Logon != "session" || state.LogonSession != 3 || state.FullRights == nil || *state.FullRights {
		t.Fatalf("fields: %+v", state.LevelState)
	}
	for _, part := range []string{"level session", "waiting", "launch-failed", "no memory", "next try"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("message lacks %q: %v", part, err)
		}
	}
}

// A dial connects to the manager of the level it names and to nothing else.
func TestDialNamesOneLevel(t *testing.T) {
	for _, tc := range []struct {
		name         string
		capabilities *protocol.CapabilitiesResult
		ok           bool
	}{
		{"the level", capabilitiesOf(protocol.LevelBackground, protocol.FeatureUserLevels), true},
		{"another level", capabilitiesOf(protocol.LevelSession, protocol.FeatureUserLevels), false},
		{"no level", capabilitiesOf("", protocol.FeatureUserLevels), false},
		{"without the feature", capabilitiesOf(protocol.LevelBackground), false},
		{"an older manager", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, dir := testLocator(t)
			putFile(t, dir, serviceFileName, explicitService)
			putFile(t, dir, testSID+".json", strings.Replace(accountWith(`{"state":"running"}`), `"background":{"state":"not-allowed"`, `"background":{"state":"running"`, 1))
			var dialed []string
			l.dialPipe = func(_ context.Context, name string) (net.Conn, error) {
				dialed = append(dialed, name)
				return serve(t, tc.capabilities, protocol.AllowOwner), nil
			}
			conn, err := l.dial(t.Context(), testSID, protocol.LevelBackground)
			if !slices.Equal(dialed, []string{`\\.\pipe\winunitd\user\` + testSID + `\background\control`}) {
				t.Fatalf("dialed %q", dialed)
			}
			if !tc.ok {
				checkOutcome(t, err, "unknown")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := protocol.NewClient(conn).Capabilities(t.Context()); err != nil {
				t.Fatalf("the connection after the dial: %v", err)
			}
		})
	}
}

// For another account's background manager the server check asks what the
// service recorded; without a value nobody can tell.
func TestRecordedRights(t *testing.T) {
	const status = `{"state":"running","fullRights":false}`
	for _, tc := range []struct{ service, status, want string }{
		{explicitService, status, ""},
		{explicitService, `{"state":"running"}`, "unknown"},
		{strings.Replace(explicitService, "42", "41", 1), status, "unknown"},
	} {
		l, dir := testLocator(t)
		putFile(t, dir, serviceFileName, tc.service)
		putFile(t, dir, testSID+".json", accountWith(tc.status))
		l.dialPipe = func(context.Context, string) (net.Conn, error) {
			return serve(t, capabilitiesOf(protocol.LevelSession, protocol.FeatureUserLevels), protocol.AllowAdmin), nil
		}
		l.verify = func(_ net.Conn, _ string, _ protocol.Level, recorded func() (bool, error)) error {
			full, err := recorded()
			if full {
				t.Error("recorded full rights")
			}
			return err
		}
		_, err := l.dial(t.Context(), testSID, protocol.LevelSession)
		if tc.want == "" && err != nil {
			t.Errorf("recorded: %v", err)
		} else {
			checkOutcome(t, err, tc.want)
		}
	}
}

func TestInvalidArgumentsAreNotDialed(t *testing.T) {
	l, _ := testLocator(t)
	l.dialPipe = func(context.Context, string) (net.Conn, error) { t.Error("dialed"); return nil, fs.ErrNotExist }
	for _, tc := range []struct {
		sid   string
		level protocol.Level
	}{{"alice", protocol.LevelSession}, {testSID + ` `, protocol.LevelSession}, {testSID + `\..`, protocol.LevelSession},
		{"S-1-5-21-1-2-3-01001", protocol.LevelSession}, {"S-1-5-21-1-2-3-4294967296", protocol.LevelSession}, {testSID, ""}, {testSID, "Session"}} {
		if _, err := l.dial(t.Context(), tc.sid, tc.level); !errors.Is(err, os.ErrInvalid) {
			t.Errorf("%q %q: %v", tc.sid, tc.level, err)
		}
	}
	if _, err := l.states(t.Context(), "alice"); !errors.Is(err, os.ErrInvalid) {
		t.Errorf("states: %v", err)
	}
}

// A manager that accepts and stays silent ends with the caller's context.
func TestDialEndsWithItsContext(t *testing.T) {
	l, dir := testLocator(t)
	putFile(t, dir, serviceFileName, explicitService)
	putFile(t, dir, testSID+".json", accountWith(`{"state":"running"}`))
	silent, server := net.Pipe()
	defer server.Close()
	l.dialPipe = func(context.Context, string) (net.Conn, error) { return silent, nil }
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := l.dial(ctx, testSID, protocol.LevelSession)
	checkOutcome(t, err, "unknown")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}
