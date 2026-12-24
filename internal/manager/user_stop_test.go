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
		if named := reports != nil && strings.Contains(reports.Error(), p.sid+" did not stop within"); named != p.deaf {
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
	h.queueIdleCleanup(h.recordLogoff(1))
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
	h.queueIdleCleanup(h.recordLogoff(1))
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
