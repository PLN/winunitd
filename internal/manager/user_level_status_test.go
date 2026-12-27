package manager

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
)

func levelState(h *UserHost, sid string, level protocol.Level) protocol.LevelStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.levelStatusLocked(userKey{sid, level})
}

func wantState(t *testing.T, h *UserHost, level protocol.Level, state, code string) protocol.LevelStatus {
	t.Helper()
	got := levelState(h, testSIDA, level)
	if got.State != state || got.Code != code {
		t.Fatalf("%s: %+v, want %s %s", level, got, state, code)
	}
	if hasInstance := got.InstanceID != ""; hasInstance != slices.Contains([]string{protocol.LevelStateRunning, protocol.LevelStateStopping}, state) {
		t.Fatalf("%s: %+v names instance %q", level, got, got.InstanceID)
	}
	return got
}

func TestStatesFollowGrantsAndSignIns(t *testing.T) {
	const background, session, admin = protocol.LevelBackground, protocol.LevelSession, protocol.LevelSessionAdmin
	h := testLevelHost(t)
	for _, level := range protocol.Levels {
		wantState(t, h, level, protocol.LevelStateNotAllowed, protocol.LevelCodeNoGrant)
	}
	units := false
	h.cfg.ProbeUserUnits = func(*runtime.UserToken) (bool, error) { return units, nil }
	mustAdmit(t, h, UserAdmission{Mode: "unit-files"})
	allowSessionAdmin(h, testSIDA)
	// Nobody has looked at the sessions yet, so nobody is known to be absent.
	wantState(t, h, session, protocol.LevelStateWaiting, protocol.LevelCodeServiceStarting)
	h.Reconcile()
	wantState(t, h, session, protocol.LevelStateNotSignedIn, protocol.LevelCodeNoSession)
	wantState(t, h, admin, protocol.LevelStateNotSignedIn, protocol.LevelCodeNoSession)

	full := h.cfg.FullToken
	h.cfg.FullToken = func(uint32, string) (*runtime.UserToken, error) { return nil, runtime.ErrNoFullRights }
	h.cfg.Sessions = func() ([]uint32, error) { return []uint32{1}, nil }
	h.Reconcile()
	wantState(t, h, session, protocol.LevelStateNotAllowed, protocol.LevelCodeNoUnitFiles)
	wantState(t, h, admin, protocol.LevelStateUnavailable, protocol.LevelCodeNoFullRights)
	// A later look that fails says more than an earlier one that found none.
	h.cfg.ProbeUserUnits = func(*runtime.UserToken) (bool, error) { return false, errors.New("access is denied") }
	h.Reconcile()
	wantState(t, h, session, protocol.LevelStateWaiting, protocol.LevelCodeLogonFailed)
	h.cfg.ProbeUserUnits = func(*runtime.UserToken) (bool, error) { return units, nil }

	units = true
	h.cfg.FullToken = full
	h.cfg.FullRights = func(*runtime.UserToken) (bool, error) { return true, nil }
	h.Logoff(1)
	h.Reconcile()
	wantState(t, h, session, protocol.LevelStateRunning, "")
	got := wantState(t, h, admin, protocol.LevelStateRunning, "")
	if got.PID != 1 || got.Logon != protocol.LevelLogonSession || *got.LogonSession != 1 || !*got.FullRights {
		t.Fatalf("session-admin %+v", got)
	}

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h.cfg.Now = func() time.Time { return now }
	h.cfg.LingerToken = func(runtime.LingerRecord) (*runtime.UserToken, error) { return nil, errNoController }
	mustLinger(t, h, testSIDA, true)
	wantState(t, h, background, protocol.LevelStateWaiting, protocol.LevelCodeServiceStarting)
	h.StartLingering()
	got = wantState(t, h, background, protocol.LevelStateWaiting, protocol.LevelCodeLogonFailed)
	if got.Reason != errNoController.Error() || !got.RetryAt.Equal(now.Add(userRecoveryMinDelay)) {
		t.Fatalf("background %+v", got)
	}
	h.managers[sessionAdminKey(testSIDA)].proc.(*fakeUserMgr).alive.Store(false)
	h.cfg.FullToken = func(uint32, string) (*runtime.UserToken, error) { return nil, errors.New("access is denied") }
	h.Reconcile()
	wantState(t, h, admin, protocol.LevelStateWaiting, protocol.LevelCodeCrashed)
}

// An instance keeps its ID until the end of all it started is confirmed.
func TestInstanceIsGoneOnlyWhenItsJobIsEmpty(t *testing.T) {
	h := testLevelHost(t)
	h.Reconcile()
	allowSessionAdmin(h, testSIDA)
	p := &failingUserMgr{fakeUserMgr: fakeUserMgr{sid: testSIDA}}
	p.alive.Store(true)
	p.fail.Store(true)
	defer p.fail.Store(false)
	h.cfg.Start = func(runtime.UserManagerSpec) (runtime.UserManagerProc, error) { return p, nil }
	h.Logon(1)
	id := wantState(t, h, protocol.LevelSessionAdmin, protocol.LevelStateRunning, "").InstanceID
	h.Logoff(1)
	got := wantState(t, h, protocol.LevelSessionAdmin, protocol.LevelStateStopping, protocol.LevelCodeCleanupPending)
	if got.InstanceID != id {
		t.Fatalf("instance %s became %s", id, got.InstanceID)
	}
	p.fail.Store(false)
	h.Reconcile()
	wantState(t, h, protocol.LevelSessionAdmin, protocol.LevelStateNotSignedIn, protocol.LevelCodeNoSession)
}

func TestLevelRunsOnceItsManagerAnswers(t *testing.T) {
	h := testLevelHost(t)
	allowSessionAdmin(h, testSIDA)
	var up atomic.Bool
	asked := make(chan string, 100)
	h.cfg.Answers = func(_ context.Context, sid string, level protocol.Level, instance string) error {
		asked <- fmt.Sprint(sid, level, instance)
		if up.Load() {
			return nil
		}
		return errors.New("the pipe does not exist")
	}
	h.Logon(1)
	first := <-asked
	<-asked
	got := levelState(h, testSIDA, protocol.LevelSessionAdmin)
	if got.State != protocol.LevelStateStarting || first != fmt.Sprint(testSIDA, protocol.LevelSessionAdmin, got.InstanceID) {
		t.Fatalf("asked %s in state %+v", first, got)
	}
	up.Store(true)
	waitCond(t, func() bool {
		return levelState(h, testSIDA, protocol.LevelSessionAdmin).State == protocol.LevelStateRunning
	})
}

func TestStatusOfTwoLevelsOfOneAccount(t *testing.T) {
	h := testLevelHost(t)
	mustAdmit(t, h, UserAdmission{Users: map[string]string{testSIDA: "enabled"}})
	mustLinger(t, h, testSIDA, true)
	c := &Control{Units: testManager(t, nil), Users: h}
	status := func() *protocol.MachineStatus {
		t.Helper()
		result, err := c.Handle(context.Background(), protocol.MethodStatus, nil)
		if err != nil {
			t.Fatal(err)
		}
		return result.(*protocol.StatusResult).Machine
	}
	before := status().State
	h.Reconcile()
	h.Logon(1)
	h.StartLingering()
	h.mu.Lock()
	background := h.managers[backgroundKey(testSIDA)].id
	h.mu.Unlock()
	m := status()
	if m.UserManagers != 1 || len(m.UserInstances) != 1 || m.UserInstances[0].InstanceID != background || len(m.UserRecovery) != 0 {
		t.Fatalf("instances %+v, recovery %+v", m.UserInstances, m.UserRecovery)
	}
	if len(m.UserLevels) != 1 || m.UserLevels[0].SID != testSIDA {
		t.Fatalf("levels %+v", m.UserLevels)
	}
	levels := m.UserLevels[0].Levels
	if levels[protocol.LevelBackground].State != protocol.LevelStateRunning || levels[protocol.LevelSession].State != protocol.LevelStateRunning || levels[protocol.LevelSessionAdmin].State != protocol.LevelStateNotAllowed {
		t.Fatalf("levels %+v", levels)
	}
	h.Logoff(1)
	if m = status(); m.State != before || m.UserLevels[0].Levels[protocol.LevelSession].State != protocol.LevelStateNotSignedIn {
		t.Fatalf("after the sign-out: machine %q, levels %+v", m.State, m.UserLevels)
	}
	if h.cfg.Levels.apply(nil, errors.New("not JSON")); status().UserLevelsError != "not JSON" {
		t.Fatalf("policy error %q", status().UserLevelsError)
	}
}

// fakeLevelFiles keeps the files in memory. fail names a file that cannot be
// written, "clean" for the removal of old ones.
type fakeLevelFiles struct {
	mu       sync.Mutex
	fail     string
	accounts map[string]map[protocol.Level]protocol.LevelStatus
	service  *protocol.ServiceLevels
}

func (f *fakeLevelFiles) change(name string, apply func()) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail == name {
		return errors.New("access is denied")
	}
	apply()
	return nil
}

func (f *fakeLevelFiles) Clean() error {
	return f.change("clean", func() { f.accounts, f.service = map[string]map[protocol.Level]protocol.LevelStatus{}, nil })
}

func (f *fakeLevelFiles) WriteAccount(sid string, levels map[protocol.Level]protocol.LevelStatus) error {
	return f.change(sid, func() { f.accounts[sid] = maps.Clone(levels) })
}

func (f *fakeLevelFiles) RemoveAccount(sid string) error {
	return f.change(sid, func() { delete(f.accounts, sid) })
}

func (f *fakeLevelFiles) WriteService(s protocol.ServiceLevels) error {
	return f.change("service", func() { f.service = &s })
}

func (f *fakeLevelFiles) setFail(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = name
}

func (f *fakeLevelFiles) level(sid string, level protocol.Level) protocol.LevelStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accounts[sid][level]
}

func (f *fakeLevelFiles) complete() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.service != nil
}

func testFilesHost(t *testing.T) (*UserHost, *fakeLevelFiles) {
	h := testLevelHost(t)
	files := &fakeLevelFiles{accounts: map[string]map[protocol.Level]protocol.LevelStatus{}}
	h.cfg.OpenLevelFiles = func() (LevelFiles, error) { return files, nil }
	return h, files
}

// Whoever reads the file while a manager runs finds that manager in it.
func TestEveryLaunchIsAnnouncedFirst(t *testing.T) {
	h, files := testFilesHost(t)
	mustAdmit(t, h, UserAdmission{Users: map[string]string{testSIDA: "enabled"}})
	if err := h.LoadGrants(); err != nil {
		t.Fatal(err)
	}
	launch := h.cfg.Start
	launches := 0
	h.cfg.Start = func(spec runtime.UserManagerSpec) (runtime.UserManagerProc, error) {
		launches++
		level, instance := protocol.Level(spec.ExtraArgs[1]), spec.ExtraArgs[3]
		if got := files.level(spec.SID, level); got.State != protocol.LevelStateStarting || got.InstanceID != instance {
			t.Errorf("launched %s %s while the file says %+v", level, instance, got)
		}
		// A session manager decides by this on the pipe name without a level.
		if got := files.level(spec.SID, protocol.LevelBackground); level == protocol.LevelSession && got.State != protocol.LevelStateNotAllowed {
			t.Errorf("background %+v", got)
		}
		return launch(spec)
	}
	h.Logon(1)
	mustLinger(t, h, testSIDA, true)
	h.StartLingering()
	if launches != 2 {
		t.Fatalf("%d launches", launches)
	}
	waitCond(t, func() bool {
		return files.level(testSIDA, protocol.LevelBackground).State == protocol.LevelStateRunning && files.level(testSIDA, protocol.LevelSession).State == protocol.LevelStateRunning
	})
	if _, err := h.DisableLinger(testSIDA); err != nil {
		t.Fatal(err)
	}
	waitCond(t, func() bool {
		return files.level(testSIDA, protocol.LevelBackground).State == protocol.LevelStateNotAllowed
	})
}

func TestNoLaunchWithoutItsStateFile(t *testing.T) {
	h, files := testFilesHost(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h.cfg.Now = func() time.Time { return now }
	mustLinger(t, h, testSIDA, true)
	mustLinger(t, h, testSIDB, true)
	files.setFail(testSIDA)
	if err := h.LoadGrants(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		h.StartLingering()
	}
	if h.Alive(testSIDA) || !h.Alive(testSIDB) {
		t.Fatalf("running %v, want only the account whose file is written", h.Running())
	}
	wantState(t, h, protocol.LevelBackground, protocol.LevelStateWaiting, protocol.LevelCodeLaunchFailed)
	if files.complete() {
		t.Fatal("the files were called complete without one")
	}
	// The next check writes it; the failure costs no delay.
	files.setFail("")
	h.scheduleReconcile()
	waitCond(t, func() bool {
		return files.level(testSIDA, protocol.LevelBackground).State == protocol.LevelStateRunning && files.complete()
	})
	// A stop does not wait for the file.
	files.setFail(testSIDA)
	if _, err := h.DisableLinger(testSIDA); err != nil || h.Alive(testSIDA) {
		t.Fatalf("alive %v, %v", h.Alive(testSIDA), err)
	}
}

func TestServiceFileWaitsForTheRemovalOfOldFiles(t *testing.T) {
	h, files := testFilesHost(t)
	files.accounts[testSIDB] = map[protocol.Level]protocol.LevelStatus{protocol.LevelBackground: {State: protocol.LevelStateRunning}}
	mustAdmit(t, h, UserAdmission{Mode: "unit-files", Users: map[string]string{testSIDA + " ": "enabled"}})
	mustLinger(t, h, testSIDA, true)
	files.setFail("clean")
	if err := h.LoadGrants(); err != nil {
		t.Fatal(err)
	}
	h.StartLingering()
	if !h.Alive(testSIDA) || files.complete() {
		t.Fatalf("alive %v, complete %v", h.Alive(testSIDA), files.complete())
	}
	files.setFail("")
	h.scheduleReconcile()
	waitCond(t, files.complete)
	files.mu.Lock()
	defer files.mu.Unlock()
	if len(files.accounts) != 1 || files.accounts[testSIDA][protocol.LevelBackground].State != protocol.LevelStateRunning || files.service.SessionAdmission != protocol.SessionAdmissionUnitFiles || files.service.PID == 0 {
		t.Fatalf("files %+v, service %+v", files.accounts, files.service)
	}
}

// Who relies on the files must not read that a signed-in account is absent.
func TestServiceFileWaitsForTheSignedInAccounts(t *testing.T) {
	h, files := testFilesHost(t)
	h.cfg.ProbeUserUnits = func(*runtime.UserToken) (bool, error) { return false, nil }
	h.cfg.Sessions = func() ([]uint32, error) { return []uint32{1}, nil }
	mustAdmit(t, h, UserAdmission{Mode: "unit-files"})
	if err := h.LoadGrants(); err != nil {
		t.Fatal(err)
	}
	if h.publishLevels(); files.complete() {
		t.Fatal("the files were called complete before a session was looked at")
	}
	h.scheduleReconcile()
	waitCond(t, files.complete)
	if got := files.level(testSIDA, protocol.LevelSession); got.Code != protocol.LevelCodeNoUnitFiles {
		t.Fatalf("session %+v", got)
	}
}

// Maintenance ends the managers while the service and its files stay.
func TestMaintenanceLeavesNoInstanceInTheFiles(t *testing.T) {
	h, files := testFilesHost(t)
	h.cfg.ProbeUserUnits = func(*runtime.UserToken) (bool, error) { return true, nil }
	mustAdmit(t, h, UserAdmission{Mode: "unit-files"})
	if err := h.LoadGrants(); err != nil {
		t.Fatal(err)
	}
	h.Logon(1)
	waitCond(t, func() bool {
		return files.level(testSIDA, protocol.LevelSession).State == protocol.LevelStateRunning
	})
	if err := ShutdownAll(context.Background(), testManager(t, nil), h); err != nil {
		t.Fatal(err)
	}
	waitCond(t, func() bool { return files.level(testSIDA, protocol.LevelSession).InstanceID == "" })
}
