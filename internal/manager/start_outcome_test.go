package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/timers"
)

func outcomeStatus(t *testing.T, m *Manager, name string) *protocol.UnitStatus {
	t.Helper()
	st, err := m.Status(name)
	if err != nil || st.Unit == nil {
		t.Fatalf("status of %s: %+v, %v", name, st, err)
	}
	return st.Unit
}

// adoptionGate holds a start right after its process was adopted, where the
// manager asks a User= process for its logon.
type adoptionGate struct {
	fakeLauncher
	fail    atomic.Bool
	hold    atomic.Bool
	adopted chan *fakeProc
	release chan struct{}
}

type adoptionGateProcess struct {
	*fakeProc
	gate *adoptionGate
}

func (g *adoptionGate) Start(ctx context.Context, spec runtime.StartSpec) (runtime.Process, error) {
	if spec.User != "" && g.fail.Load() {
		return nil, errors.New("file is in use")
	}
	p, err := g.fakeLauncher.Start(ctx, spec)
	if err != nil || spec.User == "" {
		return p, err
	}
	return &adoptionGateProcess{fakeProc: p.(*fakeProc), gate: g}, nil
}

func (p *adoptionGateProcess) AccountLogon() (string, uint32) {
	if p.gate.hold.Load() {
		p.gate.adopted <- p.fakeProc
		<-p.gate.release
	}
	return "", 0
}

// A unit that failed before is started again. While that start is in progress,
// the outcome of another unit must not end its process.
func TestOtherUnitCannotEndStartInProgress(t *testing.T) {
	dir := &accountDirectory{}
	launch := &adoptionGate{adopted: make(chan *fakeProc, 1), release: make(chan struct{})}
	base := t.TempDir()
	units := filepath.Join(base, "units")
	if err := os.MkdirAll(units, 0o755); err != nil {
		t.Fatal(err)
	}
	writeUnit(t, units, "work.service", "[Unit]\nFormatVersion=2\n[Service]\nExecStart=C:\\Tools\\work.exe\nUser=EXAMPLE\\alice\n")
	writeUnit(t, units, "other.service", "[Service]\nExecStart=C:\\Tools\\other.exe\n")
	m, err := New(Config{BaseDir: base, Launch: launch, LookupAccount: dir.lookup})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Reload(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopAll(m) })
	release := sync.OnceFunc(func() { close(launch.release) })
	t.Cleanup(release)

	launch.fail.Store(true)
	if _, err := m.Start(context.Background(), "work"); err == nil {
		t.Fatal("injected failure missing")
	}
	launch.fail.Store(false)
	launch.hold.Store(true)
	done := make(chan error, 1)
	go func() { _, err := m.Start(context.Background(), "work"); done <- err }()
	proc := <-launch.adopted
	if st := outcomeStatus(t, m, "work"); st.ActiveState != "activating" || st.SubState != "start" {
		t.Errorf("start in progress shows %s/%s", st.ActiveState, st.SubState)
	}
	if _, err := m.Start(context.Background(), "other"); err != nil {
		t.Fatal(err)
	}
	release()
	if err := waitErr(t, done); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // a wrong cleanup waits for the start to end
	st := outcomeStatus(t, m, "work")
	if !proc.Alive() || st.ActiveState != "active" || st.MainPID == 0 {
		t.Fatalf("after another unit's start: alive=%v, %+v", proc.Alive(), st)
	}
}

// flakyLauncher fails every launch while failing is set.
type flakyLauncher struct {
	fakeLauncher
	failing  atomic.Bool
	attempts atomic.Int32
	mu       sync.Mutex
	last     *fakeProc
}

func (l *flakyLauncher) Start(ctx context.Context, spec runtime.StartSpec) (runtime.Process, error) {
	l.attempts.Add(1)
	if l.failing.Load() {
		return nil, errors.New("file is in use")
	}
	p, err := l.fakeLauncher.Start(ctx, spec)
	if err == nil {
		l.mu.Lock()
		l.last = p.(*fakeProc)
		l.mu.Unlock()
	}
	return p, err
}

func (l *flakyLauncher) die(code uint32) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.last.die(code)
}

func retryStep(t *testing.T, fk *timers.Fake, m *Manager, attempts func() int32, want int32) {
	t.Helper()
	advanceArmed(t, fk, 5*time.Second)
	waitCond(t, func() bool { return attempts() == want })
}

const flakyService = "[Unit]\nStartLimitBurst=0\n[Service]\nExecStart=C:\\Tools\\work.exe\nRestart=always\nRestartSec=5s\n"

// A launch that fails is retried like a process that exits, on the first start
// and on every restart, and status shows the reason until the unit runs.
func TestFailedLaunchIsRetriedUntilItWorks(t *testing.T) {
	for _, first := range []bool{true, false} {
		name := "restart"
		if first {
			name = "first start"
		}
		t.Run(name, func(t *testing.T) {
			launch := &flakyLauncher{}
			m, fk := managerWithFake(t, launch, map[string]string{"work.service": flakyService})
			launch.failing.Store(first)
			_, err := m.Start(context.Background(), "work")
			if first != (err != nil) {
				t.Fatalf("start = %v", err)
			}
			attempts := int32(1)
			if !first {
				launch.failing.Store(true)
				launch.die(42)
				waitSub(t, m, "work.service", core.SubAutoRestart)
				if st := outcomeStatus(t, m, "work"); st.Error != "exit status 42" {
					t.Fatalf("waiting after exit 42 shows %q", st.Error)
				}
				attempts++
				retryStep(t, fk, m, launch.attempts.Load, attempts)
			}
			for range 2 {
				waitSub(t, m, "work.service", core.SubAutoRestart)
				if st := outcomeStatus(t, m, "work"); st.ActiveState != "activating" || !strings.Contains(st.Error, "file is in use") || st.RestartDelaySec != 5 {
					t.Fatalf("waiting after a failed launch: %+v", st)
				}
				attempts++
				retryStep(t, fk, m, launch.attempts.Load, attempts)
			}
			waitSub(t, m, "work.service", core.SubAutoRestart)
			launch.failing.Store(false)
			retryStep(t, fk, m, launch.attempts.Load, attempts+1)
			waitState(t, m, "work.service", core.Active)
			if st := outcomeStatus(t, m, "work"); st.Error != "" || st.MainPID == 0 {
				t.Fatalf("after recovery: %+v", st)
			}
		})
	}
}

// An explicit start replaces the wait, whether it works or fails.
func TestExplicitStartReplacesRestartWait(t *testing.T) {
	for _, fails := range []bool{false, true} {
		name := "works"
		if fails {
			name = "fails"
		}
		t.Run(name, func(t *testing.T) {
			launch := &flakyLauncher{}
			m, fk := managerWithFake(t, launch, map[string]string{"work.service": flakyService})
			if _, err := m.Start(context.Background(), "work"); err != nil {
				t.Fatal(err)
			}
			launch.die(1)
			waitSub(t, m, "work.service", core.SubAutoRestart)
			waitCond(t, func() bool { return fk.WaitingAt(5 * time.Second) })
			fk.Advance(2 * time.Second)
			launch.failing.Store(fails)
			if _, err := m.Start(context.Background(), "work"); fails != (err != nil) {
				t.Fatalf("explicit start = %v", err)
			}
			if fails {
				waitCond(t, func() bool { return fk.WaitingAt(5 * time.Second) })
			}
			fk.Advance(3 * time.Second) // the first wait would end here
			time.Sleep(20 * time.Millisecond)
			if got := launch.attempts.Load(); got != 2 {
				t.Fatalf("launches = %d, want 2: the replaced wait still ran", got)
			}
			if !fails {
				assertState(t, m, "work.service", core.Active)
				return
			}
			launch.failing.Store(false)
			fk.Advance(2 * time.Second)
			waitState(t, m, "work.service", core.Active)
			if got := launch.attempts.Load(); got != 3 {
				t.Fatalf("launches = %d, want 3", got)
			}
		})
	}
}

// A restart that may not run when it is due ends the wait. Nothing would come
// back for it, so the unit must not keep showing one.
func TestSkippedRestartEndsTheWait(t *testing.T) {
	launch := &flakyLauncher{}
	m, fk := managerWithFake(t, launch, map[string]string{
		"work.service": strings.Replace(flakyService, "[Unit]\n", "[Unit]\nRequiresInteractiveSession=yes\n", 1),
	})
	var present atomic.Bool
	present.Store(true)
	m.cfg.HasInteractiveSession = present.Load
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	present.Store(false)
	launch.die(1)
	waitSub(t, m, "work.service", core.SubAutoRestart)
	advanceArmed(t, fk, 5*time.Second)
	waitState(t, m, "work.service", core.Inactive)
	if st := outcomeStatus(t, m, "work"); st.SubState != "" || st.RestartDelaySec != 0 {
		t.Fatalf("skipped restart left %+v", st)
	}
	present.Store(true)
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	assertState(t, m, "work.service", core.Active)
}

// The start limit says why there is no next attempt, not only that there is none.
func TestStartLimitKeepsLastFailure(t *testing.T) {
	launch := &flakyLauncher{}
	m, fk := managerWithFake(t, launch, map[string]string{
		"work.service": strings.Replace(flakyService, "StartLimitBurst=0", "StartLimitIntervalSec=60s\nStartLimitBurst=2", 1),
	})
	launch.failing.Store(true)
	if _, err := m.Start(context.Background(), "work"); err == nil {
		t.Fatal("injected failure missing")
	}
	waitSub(t, m, "work.service", core.SubAutoRestart)
	retryStep(t, fk, m, launch.attempts.Load, 2)
	waitState(t, m, "work.service", core.Failed)
	if st := outcomeStatus(t, m, "work"); st.Reason != core.ReasonStartLimit || !strings.Contains(st.Error, "file is in use") {
		t.Fatalf("exhausted unit shows reason %q, error %q", st.Reason, st.Error)
	}
}

type failingHelperLauncher struct{ flakyLauncher }

func (l *failingHelperLauncher) Start(ctx context.Context, spec runtime.StartSpec) (runtime.Process, error) {
	if strings.Contains(spec.Argv[0], "stop") {
		return nil, errors.New("helper is missing")
	}
	return l.flakyLauncher.Start(ctx, spec)
}

// The exit code of the main process comes first; a failing ExecStop= is added.
func TestExitReasonSurvivesFailingHelper(t *testing.T) {
	launch := &failingHelperLauncher{}
	m, _ := managerWithFake(t, launch, map[string]string{
		"work.service": "[Service]\nExecStart=C:\\Tools\\work.exe\nExecStop=C:\\Tools\\stop.exe\n",
	})
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	launch.die(42)
	waitState(t, m, "work.service", core.Failed)
	st := outcomeStatus(t, m, "work")
	if !strings.HasPrefix(st.Error, "exit status 42; ExecStop: ") || !strings.Contains(st.Error, "helper is missing") {
		t.Fatalf("error = %q", st.Error)
	}
}

// Real processes return from Start before a oneshot has exited; its failure is
// then a failed wait. That must be retried too.
func TestOneshotFailedWaitIsRetried(t *testing.T) {
	launch := &heldOneshotLauncher{created: make(chan *fakeProc, 2)}
	m, fk := managerWithFake(t, launch, map[string]string{
		"init.service": "[Service]\nType=oneshot\nExecStart=C:\\Tools\\init.exe\nRestart=on-failure\nRestartSec=5s\n",
	})
	done := startOneshot(m, context.Background(), "init")
	awaitOneshotProcess(t, launch).die(3)
	if r := awaitOneshotReply(t, done); r.err == nil {
		t.Fatal("exit 3 reported success")
	}
	waitUntil(t, 5*time.Second, func() bool {
		st, err := m.Status("init")
		return err == nil && st.Unit.SubState == "auto-restart" && strings.Contains(st.Unit.Error, "exit status 3")
	})
	advanceArmed(t, fk, 5*time.Second)
	awaitOneshotProcess(t, launch).die(0)
	waitState(t, m, "init.service", core.Inactive)
	if got := len(launch.specs()); got != 2 {
		t.Fatalf("launches = %d, want 2", got)
	}
}

// The start of a proxy can fail after Windows did start its target. A removed
// unit must keep that target until a stop has dealt with it.
func TestRemovedProxyKeepsTargetOfFailedStart(t *testing.T) {
	for _, removal := range []string{"shutdown", "stop after a second reload"} {
		t.Run(removal, func(t *testing.T) {
			target := newFakeSCM("example-old")
			m := managerWithSCM(t, &fakeLauncher{}, &uncertainReloadSCM{SCM: target}, map[string]string{
				"proxy.service": "[Service]\nType=scm\nServiceName=example-old\nRestart=always\nRestartSec=60s\n"})
			if _, err := m.Start(context.Background(), "proxy"); err == nil {
				t.Fatal("injected failure missing")
			}
			if err := os.Remove(filepath.Join(m.cfg.UnitsDir(), "proxy.service")); err != nil {
				t.Fatal(err)
			}
			if _, err := m.Reload(); err != nil {
				t.Fatal(err)
			}
			var err error
			if removal == "shutdown" {
				err = m.Shutdown(context.Background())
			} else if _, err = m.Reload(); err == nil {
				_, err = m.Stop("proxy")
			}
			if err != nil {
				t.Fatal(err)
			}
			if st, err := target.Query("example-old"); err != nil || st.State != runtime.SCMStopped {
				t.Fatalf("target after removal and stop: %+v, %v", st, err)
			}
		})
	}
}

// refusingLauncher fails as Windows does for a setting that it does not support.
type refusingLauncher struct{ attempts atomic.Int32 }

func (l *refusingLauncher) Start(context.Context, runtime.StartSpec) (runtime.Process, error) {
	l.attempts.Add(1)
	return nil, errors.New("configuration: set unit job cpu rate: not supported")
}

func TestRefusedSettingIsNotRetried(t *testing.T) {
	m := managerWith(t, &refusingLauncher{}, map[string]string{
		"work.service": "[Service]\nExecStart=C:\\Tools\\work.exe\nCPUQuota=50%\nRestart=always\nRestartSec=60s\n"})
	if _, err := m.Start(context.Background(), "work"); err == nil {
		t.Fatal("injected refusal missing")
	}
	if st := outcomeStatus(t, m, "work"); st.ActiveState != "failed" || st.Reason != core.ReasonConfiguration {
		t.Fatalf("after a refused setting: %+v", st)
	}
}

// The output of the crashed process can take longer than TimeoutStopSec to
// reach the journal. Restart=always has to continue once it did.
func TestRestartWaitsAgainForPreviousOutput(t *testing.T) {
	const name = "work.service"
	l := &hangJournalLauncher{}
	m, clock := managerWithFake(t, l, map[string]string{
		name: "[Unit]\nStartLimitBurst=0\n[Service]\nExecStart=C:\\Tools\\work.exe\nRestart=always\nRestartSec=2s\nTimeoutStopSec=30s\n"})
	t.Cleanup(l.closePipes)
	if _, err := m.Start(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	l.dieLast(42)
	waitCond(t, func() bool { return clock.WaitingAt(2 * time.Second) })
	clock.Advance(2 * time.Second)
	waitHungLaunchJournal(t, m, clock, l, name)
	clock.Advance(30 * time.Second)
	waitSub(t, m, name, core.SubAutoRestart)
	if st := outcomeStatus(t, m, name); !strings.Contains(st.Error, "journal finalization") {
		t.Fatalf("status does not say what the restart waits for: %+v", st)
	}
	if l.nstarts() != 1 {
		t.Fatal("restarted before the previous output was complete")
	}
	l.closePipes()
	waitCond(t, func() bool { return clock.WaitingAt(2 * time.Second) })
	clock.Advance(2 * time.Second)
	waitCond(t, func() bool { return l.nstarts() == 2 })
	waitState(t, m, name, core.Active)
}

// A stop waits for output after it has let go of the unit. By then a new start
// may have attached its own, which the stop must leave alone.
func TestStopWaitsOnlyForItsOwnOutput(t *testing.T) {
	const name = "work.service"
	l := &hangJournalLauncher{}
	m := managerWith(t, l, map[string]string{name: "[Service]\nExecStart=C:\\Tools\\work.exe\n"})
	t.Cleanup(l.closePipes)
	if _, err := m.Start(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	l.closePipes()
	unlock := m.ops.lock(name)
	var startErr error
	if _, err := m.stopUnitAfterLock(context.Background(), name, sync.OnceFunc(func() {
		unlock()
		_, startErr = m.Start(context.Background(), name)
	})); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if startErr != nil {
		t.Fatal(startErr)
	}
	if st := outcomeStatus(t, m, name); st.ActiveState != "active" || len(st.PendingCleanup) != 0 {
		t.Fatalf("new process after the stop: %+v", st)
	}
}

// A start right after a stop can wait in vain for the output of the stopped
// process. A restart would then run what a later reload brought.
func TestStartThatWaitedForStoppedOutputIsNotRetried(t *testing.T) {
	const name = "work.service"
	l := &hangJournalLauncher{}
	m, clock := managerWithFake(t, l, map[string]string{
		name: "[Unit]\nStartLimitBurst=0\n[Service]\nExecStart=C:\\Tools\\work.exe\nRestart=always\nRestartSec=2s\nTimeoutStopSec=30s\n"})
	t.Cleanup(l.closePipes)
	if _, err := m.Start(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	stopped, started := make(chan error, 1), make(chan error, 1)
	go func() { _, err := m.Stop(name); stopped <- err }()
	waitCond(t, func() bool {
		unlock, free := m.ops.tryLock(name)
		if free {
			unlock()
		}
		return free && clock.WaitingAt(30*time.Second)
	})
	clock.Advance(time.Second) // tells the wait of the start from that of the stop
	go func() { _, err := m.Start(context.Background(), name); started <- err }()
	waitHungLaunchJournal(t, m, clock, l, name)
	clock.Advance(30 * time.Second)
	if waitErr(t, stopped) == nil || waitErr(t, started) == nil {
		t.Fatal("finished without the output")
	}
	if st := outcomeStatus(t, m, name); st.ActiveState != "failed" || st.Error == "" {
		t.Fatalf("after the start gave up: %+v", st)
	}
}
