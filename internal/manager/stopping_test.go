package manager

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
)

// stuckStartLauncher keeps the launch of one unit inside the OS, whatever its
// context says, and creates the process once released.
type stuckStartLauncher struct {
	fakeLauncher
	stuck            string
	entered, release chan struct{}
	late             runtime.Process
}

func (l *stuckStartLauncher) Start(ctx context.Context, spec runtime.StartSpec) (runtime.Process, error) {
	if spec.Unit != l.stuck {
		return l.fakeLauncher.Start(ctx, spec)
	}
	close(l.entered)
	<-l.release
	var err error
	l.late, err = l.fakeLauncher.Start(context.Background(), spec)
	return l.late, err
}

// The Windows call that creates a process as another account can block for good
// while Windows shuts down. A start inside it must neither hold up the shutdown
// nor be forgotten: the daemon job may not be closed while it is out.
func TestShutdownEndsWhileStartIsStuck(t *testing.T) {
	l := &stuckStartLauncher{stuck: "stuck.service", entered: make(chan struct{}), release: make(chan struct{})}
	m, clock := managerWithFake(t, l, map[string]string{
		"stuck.service": "[Unit]\nAfter=work.service\n" + boundWorker,
		"work.service":  boundWorker,
	})
	var once sync.Once
	release := func() { once.Do(func() { close(l.release) }) }
	defer release()
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	started := make(chan error, 1)
	go func() { _, err := m.Start(context.Background(), "stuck"); started <- err }()
	<-l.entered

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := shutdownAdvancing(ctx, clock, m, nil)
	if !errors.Is(err, ErrLaunchPending) || ctx.Err() != nil || !strings.Contains(err.Error(), "stuck.service: launch did not return") {
		t.Fatalf("shutdown with a stuck start: %v", err)
	}
	assertState(t, m, "work.service", core.Inactive)
	if err := m.CloseContext(ctx); !errors.Is(err, ErrLaunchPending) {
		t.Fatalf("another close forgot the stuck start: %v", err)
	}

	release()
	if err := waitErr(t, started); err == nil {
		t.Fatal("a start overtaken by shutdown reported success")
	}
	waitCond(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.units["stuck.service"].operations == 0
	})
	if l.late.Alive() {
		t.Fatal("the late process was left running")
	}
	if err := ShutdownAll(ctx, m, nil); err != nil {
		t.Fatalf("shutdown after the launch returned: %v", err)
	}
}

// endingProcess takes until release to end.
type endingProcess struct {
	runtime.Process
	stopping, release chan struct{}
}

func (p *endingProcess) Stop(timeout time.Duration) error {
	close(p.stopping)
	<-p.release
	return p.Process.Stop(timeout)
}

type endingProcessLauncher struct {
	fakeLauncher
	proc *endingProcess
}

func (l *endingProcessLauncher) Start(ctx context.Context, spec runtime.StartSpec) (runtime.Process, error) {
	p, err := l.fakeLauncher.Start(ctx, spec)
	l.proc.Process = p
	return l.proc, err
}

// A cancelled start that has its process already ends it, for which it may use
// all of TimeoutStopSec. Shutdown waits for that.
func TestShutdownWaitsForStartEndingItsProcess(t *testing.T) {
	proc := &endingProcess{stopping: make(chan struct{}), release: make(chan struct{})}
	m, clock := managerWithFake(t, &endingProcessLauncher{proc: proc}, map[string]string{
		"work.service": "[Service]\nType=notify\nExecStart=C:\\Tools\\worker.exe\nTimeoutStartSec=1h\nTimeoutStopSec=30s\n",
	})
	started := make(chan error, 1)
	go func() { _, err := m.Start(context.Background(), "work"); started <- err }()
	waitCond(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.units["work.service"].proc != nil
	})
	done := make(chan error, 1)
	go func() { done <- m.Shutdown(context.Background()) }()
	<-proc.stopping
	for range 2 * closeLaunchGrace / time.Second {
		clock.Advance(time.Second)
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("shutdown did not wait for the process to end: %v", err)
	default:
	}
	close(proc.release)
	if err := waitErr(t, done); err != nil {
		t.Fatal(err)
	}
	if err := waitErr(t, started); err == nil {
		t.Fatal("a start overtaken by shutdown reported success")
	}
}

// A dependent unit that fails to stop fails the operation by name, together
// with every other one. Restart starts the units again first.
func TestStopAndRestartNameDependentsThatFailedToStop(t *testing.T) {
	const dependent = "[Unit]\nRequires=peer.service\nAfter=peer.service\n"
	files := map[string]string{
		"peer.service":  boundWorker,
		"alpha.service": dependent + cooperativeService,
		"beta.service":  dependent + cooperativeService,
	}
	for _, action := range []string{"stop", "restart", "bound"} {
		t.Run(action, func(t *testing.T) {
			if action == "bound" {
				files = map[string]string{"peer.service": boundWorker}
				for _, name := range []string{"alpha.service", "beta.service"} {
					files[name] = "[Unit]\nBindsTo=peer.service\n" + cooperativeService
				}
			}
			m := managerWith(t, &failingStopLauncher{}, files)
			for _, name := range []string{"alpha", "beta"} {
				if _, err := m.Start(context.Background(), name); err != nil {
					t.Fatal(err)
				}
			}
			want := core.Inactive
			var err error
			switch action {
			case "stop":
				_, err = m.Stop("peer")
			case "restart":
				_, err = m.Restart(context.Background(), "peer")
				want = core.Active
			case "bound":
				m.mu.Lock()
				peer := m.units["peer.service"].proc.(*fakeProc)
				m.mu.Unlock()
				peer.die(1)
				var op *protocol.OperationResult
				waitCond(t, func() bool {
					m.mu.Lock()
					id := m.units["alpha.service"].lastOperationID
					m.mu.Unlock()
					op, _ = m.Operation(id)
					return op != nil && op.Origin == "dependency" && op.State != "running"
				})
				if op.State == "failed" {
					err = errors.New(op.Error)
				}
				want = core.Failed
			}
			if err == nil {
				t.Fatal("the failures of the dependents were hidden")
			}
			alpha, beta := strings.Index(err.Error(), "alpha.service: "), strings.Index(err.Error(), "beta.service: ")
			if alpha < 0 || beta < alpha {
				t.Fatalf("error does not name both units in order: %v", err)
			}
			assertState(t, m, "peer.service", want)
		})
	}
}

// An ExecStop helper that overruns leaves its unit failed, because cleanup is
// pending. Once the helper is gone Restart= applies after all, once, unless a
// stop came in between.
func TestRestartRefusedByStopHelperIsTakenUp(t *testing.T) {
	for _, tc := range []struct {
		name     string
		watchdog bool
		policy   string
		between  string
		restarts bool
	}{
		{name: "exit", policy: "always", restarts: true},
		{name: "watchdog", watchdog: true, policy: "always", restarts: true},
		{name: "refused start", policy: "always", between: "start", restarts: true},
		{name: "stop", policy: "always", between: "stop"},
		{name: "no policy", policy: "no"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &cooperativeLauncher{mode: "late", entered: make(chan struct{}), release: make(chan struct{})}
			m, clock := managerWithFake(t, l, map[string]string{"work.service": cooperativeService + "Restart=" + tc.policy + "\nRestartSec=2s\n"})
			if _, err := m.Start(context.Background(), "work"); err != nil {
				t.Fatal(err)
			}
			m.mu.Lock()
			rt := m.units["work.service"]
			first, owner := rt.proc.(*fakeProc), runtimeIdentity{name: "work.service", record: rt, gen: rt.gen}
			m.mu.Unlock()
			if tc.watchdog {
				go m.onWatchdogTimeout(owner)
			} else {
				first.die(42)
			}
			<-l.entered
			clock.Advance(4 * time.Second)
			waitCond(t, func() bool {
				m.mu.Lock()
				defer m.mu.Unlock()
				return rt.state == core.Failed && rt.proc == nil && rt.cleanup == cleanupHelper
			})
			switch tc.between {
			case "start":
				if _, err := m.Start(context.Background(), "work"); err == nil {
					t.Fatal("start admitted while the helper is pending")
				}
			case "stop":
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
				_, _ = m.StopContext(ctx, "work") // accepted; it waits for the helper
				cancel()
			}
			close(l.release)
			waitCond(t, func() bool { m.mu.Lock(); defer m.mu.Unlock(); return len(m.stopHelpers) == 0 })
			if !tc.restarts {
				waitCond(t, func() bool { m.mu.Lock(); defer m.mu.Unlock(); return rt.operations == 0 })
				m.mu.Lock()
				defer m.mu.Unlock()
				if rt.sub == core.SubAutoRestart || rt.restartCancel != nil || rt.refusedRestart != nil {
					t.Fatalf("restart reserved: %s/%s", rt.state, rt.sub)
				}
				return
			}
			waitCond(t, func() bool { return clock.WaitingAt(2 * time.Second) })
			waitSub(t, m, "work.service", core.SubAutoRestart)
			clock.Advance(2 * time.Second)
			waitState(t, m, "work.service", core.Active)
			l.mode, l.entered = "cooperate", nil // for the stop that ends the test
			var programs []string
			for _, spec := range l.specs() {
				programs = append(programs, strings.TrimSuffix(strings.TrimPrefix(spec.Argv[0], `C:\Tools\`), ".exe"))
			}
			if want := []string{"work", "stop", "work"}; !slices.Equal(programs, want) {
				t.Fatalf("launches = %v, want %v", programs, want)
			}
		})
	}
}

func TestResourceLimitKeepsTheExitStatus(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&runtime.ExitStatus{Code: 42}, "resource-limit; exit status 42"},
		{errors.New("resource-limit"), "resource-limit"}, // the exit was not seen
		{nil, "resource-limit"},
	} {
		got := processExitCompletion{waitErr: tc.err, limitHit: true}.message()
		if got != tc.want || core.StatusReason(got) != core.ReasonResourceLimit {
			t.Errorf("message for %v = %q, want %q", tc.err, got, tc.want)
		}
	}
}
