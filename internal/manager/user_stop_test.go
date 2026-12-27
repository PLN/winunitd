package manager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
)

// stoppableUserMgr is a user manager that can be asked to stop. One that is not
// deaf ends when it is asked.
type stoppableUserMgr struct {
	fakeUserMgr
	deaf        bool
	asked       atomic.Int32
	onKill      func()
	aliveAtKill atomic.Bool
	ended       chan struct{}
	once        sync.Once
}

func newStoppable(sid string, deaf bool) *stoppableUserMgr {
	p := &stoppableUserMgr{deaf: deaf, ended: make(chan struct{})}
	p.sid = sid
	p.alive.Store(true)
	return p
}

func (p *stoppableUserMgr) end() {
	p.alive.Store(false)
	p.once.Do(func() { close(p.ended) })
}

func (p *stoppableUserMgr) RequestStop() error {
	p.asked.Add(1)
	if !p.deaf {
		p.end()
	}
	return nil
}

func (p *stoppableUserMgr) Wait(ctx context.Context) error {
	select {
	case <-p.ended:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *stoppableUserMgr) Kill() error {
	if p.onKill != nil {
		p.onKill()
	}
	p.aliveAtKill.Store(p.Alive())
	p.end()
	return p.fakeUserMgr.Kill()
}

// stoppableHost runs count user managers, deaf ones first.
func stoppableHost(t *testing.T, limit time.Duration, count, deaf int) (*UserHost, []*stoppableUserMgr) {
	t.Helper()
	sids := map[uint32]string{}
	procs := map[string]*stoppableUserMgr{}
	var list []*stoppableUserMgr
	for i := range count {
		sid := fmt.Sprintf("S-1-5-21-1-2-3-%d", 4000+i)
		sids[uint32(i+1)] = sid
		procs[sid] = newStoppable(sid, i < deaf)
		list = append(list, procs[sid])
	}
	h, _, _ := testUserHost(t, sids, nil)
	h.cfg.StopLimit = limit
	h.cfg.Start = func(spec runtime.UserManagerSpec) (runtime.UserManagerProc, error) { return procs[spec.SID], nil }
	for i := range count {
		h.Logon(uint32(i + 1))
	}
	return h, list
}

// More managers than shutdown workers: all are asked before the first is
// terminated, and those that do not listen share one limit and are named.
func TestShutdownAsksEveryUserManagerFirst(t *testing.T) {
	const limit = 400 * time.Millisecond
	h, procs := stoppableHost(t, limit, 2*userShutdownWorkers+1, userShutdownWorkers+2)
	for _, p := range procs {
		p.onKill = func() {
			for _, other := range procs {
				if other.asked.Load() != 1 {
					t.Error("a manager was terminated before every manager was asked")
				}
			}
		}
	}
	m := managerWith(t, &fakeLauncher{}, map[string]string{})
	started := time.Now()
	if err := ShutdownAll(context.Background(), m, h); err != nil {
		t.Fatalf("a forced end failed the shutdown: %v", err)
	}
	if took := time.Since(started); took < limit || took > 2*limit {
		t.Fatalf("shutdown took %v, want one limit of %v", took, limit)
	}
	reports := h.TakeStopReports()
	for _, p := range procs {
		if p.aliveAtKill.Load() != p.deaf || p.kills.Load() != 1 {
			t.Errorf("%s: terminated alive=%v, cleanups=%d, deaf=%v", p.sid, p.aliveAtKill.Load(), p.kills.Load(), p.deaf)
		}
		if named := reports != nil && strings.Contains(reports.Error(), p.sid+" (session) did not stop within"); named != p.deaf {
			t.Errorf("%s: reported=%v, deaf=%v", p.sid, named, p.deaf)
		}
	}
	if h.TakeStopReports() != nil {
		t.Error("reports are taken twice")
	}
}

// A sign-out waits only a second at a time; the manager keeps its whole limit,
// and a shutdown joins that stop instead of asking again.
func TestSignOutLeavesTheManagerItsWholeLimit(t *testing.T) {
	const limit = 1500 * time.Millisecond
	h, procs := stoppableHost(t, limit, 1, 1)
	var reported atomic.Pointer[string]
	h.cfg.ReportStop = func(reason string) { reported.Store(&reason) }
	started := time.Now()
	h.queueAccountCleanup(h.recordLogoff(1))
	waitUntil(t, 5*time.Second, func() bool { return procs[0].kills.Load() == 1 })
	if took := time.Since(started); took < limit {
		t.Fatalf("terminated after %v, limit %v", took, limit)
	}
	waitUntil(t, 5*time.Second, func() bool { return h.ManagerCount() == 0 && reported.Load() != nil })
	if procs[0].asked.Load() != 1 || !strings.Contains(*reported.Load(), "did not stop within") {
		t.Fatalf("asked %d times, reported %q", procs[0].asked.Load(), *reported.Load())
	}
}

func TestShutdownJoinsAStopInProgress(t *testing.T) {
	h, procs := stoppableHost(t, time.Second, 1, 1)
	started := time.Now()
	h.queueAccountCleanup(h.recordLogoff(1))
	waitUntil(t, time.Second, func() bool { return procs[0].asked.Load() == 1 })
	time.Sleep(200 * time.Millisecond)
	if err := h.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(started); took > 1190*time.Millisecond || procs[0].asked.Load() != 1 || procs[0].kills.Load() != 1 {
		t.Fatalf("took %v, asked %d, cleanups %d", took, procs[0].asked.Load(), procs[0].kills.Load())
	}
}

// Nothing of a manager's units runs yet when its launch failed or came too late.
func TestLateLaunchIsTerminatedWithoutAsking(t *testing.T) {
	h, _, _ := testUserHost(t, map[uint32]string{1: testSIDA}, nil)
	p := newStoppable(testSIDA, true)
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	h.cfg.Start = func(runtime.UserManagerSpec) (runtime.UserManagerProc, error) {
		close(entered)
		<-release
		return p, nil
	}
	go func() { h.Logon(1); close(done) }()
	awaitNativeWork(t, entered)
	stopped := make(chan error, 1)
	go func() { stopped <- h.Shutdown(context.Background()) }()
	waitCond(t, func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.closed })
	close(release)
	if err := waitErr(t, stopped); err != nil {
		t.Fatal(err)
	}
	awaitNativeWork(t, done)
	if p.asked.Load() != 0 || p.kills.Load() != 1 || h.ManagerCount() != 0 {
		t.Fatalf("asked %d, cleanups %d", p.asked.Load(), p.kills.Load())
	}
}

// Maintenance succeeds and still records the manager it had to terminate; a
// manager that cannot be confirmed as ended fails it.
func TestMaintenanceRecordsAForcedUserManager(t *testing.T) {
	h, procs := stoppableHost(t, 100*time.Millisecond, 1, 1)
	var recorded error
	c := &Control{Units: managerWith(t, &fakeLauncher{}, map[string]string{}), Users: h, ReportStops: func(err error) { recorded = err }}
	if _, err := c.enterMaintenance(context.Background(), protocol.MaintenanceParams{}); err != nil {
		t.Fatal(err)
	}
	if recorded == nil || !strings.Contains(recorded.Error(), procs[0].sid) {
		t.Fatalf("recorded %v", recorded)
	}

	failing := &failingUserMgr{fakeUserMgr: fakeUserMgr{sid: testSIDA}}
	failing.alive.Store(true)
	failing.fail.Store(true)
	defer failing.fail.Store(false)
	h, _, _ = testUserHost(t, map[uint32]string{1: testSIDA}, nil)
	h.cfg.Start = func(runtime.UserManagerSpec) (runtime.UserManagerProc, error) { return failing, nil }
	h.Logon(1)
	if err := h.Shutdown(context.Background()); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unconfirmed end: %v", err)
	}
}

// #66: a logon or creation that Windows does not return from holds a shutdown
// for the grace only, and is named once. A manager that is still in its orderly
// stop by then is no such launch: it is waited for and does not fail the stop.
func TestShutdownGivesUpOnLaunchesThatDoNotReturn(t *testing.T) {
	const limit = closeLaunchGrace + time.Second
	const sidC = "S-1-5-21-1-2-3-1003"
	h, _, _ := testUserHost(t, map[uint32]string{1: testSIDA, 2: testSIDB, 4: sidC}, nil)
	h.cfg.StopLimit = limit
	query := h.cfg.QueryToken
	release, entered := make(chan struct{}), make(chan struct{}, 2)
	h.cfg.QueryToken = func(id uint32) (*runtime.UserToken, error) {
		if id == 7 {
			entered <- struct{}{}
			<-release
		}
		return query(id)
	}
	stopping, late, quick := newStoppable(testSIDB, true), newStoppable(testSIDA, false), newStoppable(sidC, false)
	h.cfg.Start = func(spec runtime.UserManagerSpec) (runtime.UserManagerProc, error) {
		switch spec.SID {
		case testSIDB:
			return stopping, nil
		case sidC:
			return quick, nil
		}
		entered <- struct{}{}
		<-release
		return late, nil
	}
	h.Logon(2)
	h.Logon(4)
	h.dispatchLogon(1, true)
	h.dispatchLogon(7, true)
	awaitNativeWork(t, entered)
	awaitNativeWork(t, entered)
	started := time.Now()
	err := h.Shutdown(context.Background())
	if took := time.Since(started); took < limit || took > limit+2*time.Second {
		t.Errorf("shutdown took %v, want about %v", took, limit)
	}
	want := "user logon of session 7: launch did not return\nuser manager " + testSIDA + " (session): launch did not return"
	if !errors.Is(err, ErrLaunchPending) || err.Error() != want {
		t.Errorf("error %v", err)
	}
	if stopping.kills.Load() != 1 || quick.aliveAtKill.Load() || quick.kills.Load() != 1 {
		t.Error("the other managers were not stopped")
	}
	close(release)
	waitCond(t, func() bool { return h.NativeWorkCount() == 0 })
	if late.asked.Load() != 0 || late.kills.Load() != 1 || h.ManagerCount() != 0 {
		t.Errorf("late launch: asked %d, cleanups %d", late.asked.Load(), late.kills.Load())
	}
	if err := h.Shutdown(context.Background()); err != nil {
		t.Errorf("retry: %v", err)
	}
}

// A lookup that ends together with the wait is not one that never returned.
func TestShutdownDoesNotReportFinishedWork(t *testing.T) {
	h, _, _ := testUserHost(t, nil, nil)
	work, err := h.acceptNativeUserWork()
	if err != nil {
		t.Fatal(err)
	}
	h.setLaunching(work, "user logon of session 1")
	if err := h.finishNativeUserWork(work, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.leftBehind(work); err != nil {
		t.Fatal(err)
	}
}

// A lingering user signs in while the logon for the grant hangs, and so has a
// manager. With many users a shutdown reaches it only after the grace.
func TestShutdownStopsAManagerBesideAHangingLogon(t *testing.T) {
	h, _ := testLingerHost(t)
	rec := runtime.LingerRecord{SID: testSIDA}
	h.acceptLingerMutation(rec, true)
	var logons atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	h.cfg.LingerToken = func(runtime.LingerRecord) (*runtime.UserToken, error) {
		if logons.Add(1) == 1 {
			close(entered)
		}
		<-release
		return nil, runtime.ErrNoLingerToken
	}
	done := make(chan struct{})
	go func() { _ = h.startLinger(rec); close(done) }()
	awaitNativeWork(t, entered)
	h.Logon(1)
	if !h.Alive(testSIDA) {
		t.Fatal("no manager for the session")
	}
	late, err := h.acceptNativeUserWork() // a start that the shutdown overtakes
	if err != nil {
		t.Fatal(err)
	}
	h.acceptUserShutdown()
	over, cancel := context.WithCancel(context.Background())
	cancel()
	if err := h.stopUserForShutdown(context.Background(), over, sessionKey(testSIDA)); err != nil || h.Alive(testSIDA) {
		t.Errorf("manager running: %v, error %v", h.Alive(testSIDA), err)
	}
	close(release)
	awaitNativeWork(t, done)
	if err := h.startLingerAccepted(rec, late); err == nil || logons.Load() != 1 {
		t.Errorf("%d logons, the last one after the shutdown began: %v", logons.Load(), err)
	}
}

// A session enumeration that hangs cannot start anything after the seal.
func TestShutdownGivesUpOnAnEnumerationThatHangs(t *testing.T) {
	h, _, _ := testUserHost(t, nil, nil)
	release, entered := make(chan struct{}), make(chan struct{})
	defer close(release)
	h.cfg.Sessions = func() ([]uint32, error) { close(entered); <-release; return nil, nil }
	h.scheduleReconcile()
	awaitNativeWork(t, entered)
	if err := h.Shutdown(context.Background()); err == nil || errors.Is(err, ErrLaunchPending) || err.Error() != "session enumeration did not return" {
		t.Fatalf("shutdown: %v", err)
	}
}

// Only a stop that failed or is overdue needs somebody's attention.
func TestStopWithinItsLimitIsNoFailedCleanup(t *testing.T) {
	h := testLevelHost(t)
	h.Reconcile()
	allowSessionAdmin(h, testSIDA)
	p := newStoppable(testSIDA, true)
	h.cfg.Start = func(runtime.UserManagerSpec) (runtime.UserManagerProc, error) { return p, nil }
	h.Logon(1)
	key := sessionAdminKey(testSIDA)
	h.recordLogoff(1)
	stop := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		if err := h.stopUser(ctx, key, true); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stop: %v", err)
		}
	}
	stop()
	wantState(t, h, protocol.LevelSessionAdmin, protocol.LevelStateStopping, "")
	h.mu.Lock()
	h.managers[key].stopDue = time.Now()
	h.mu.Unlock()
	stop()
	wantState(t, h, protocol.LevelSessionAdmin, protocol.LevelStateStopping, protocol.LevelCodeCleanupPending)
	p.end()
	if err := h.stopUser(t.Context(), key, true); err != nil {
		t.Fatal(err)
	}
	wantState(t, h, protocol.LevelSessionAdmin, protocol.LevelStateNotSignedIn, protocol.LevelCodeNoSession)
}
