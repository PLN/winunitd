package manager

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/PLN/winunitd/internal/journal"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/unit"
)

const maxStopHelpers = 32

// closeLaunchGrace bounds how long Close waits for cancelled stop-helper
// launches that have not returned, and Shutdown for cancelled starts. The
// Windows call that creates a process as another account can block for good
// while Windows shuts down.
const closeLaunchGrace = 5 * time.Second

// ErrLaunchPending reports that Close left a launch behind that is still inside
// the OS. The daemon job must then stay open until the daemon process ends, so
// that Windows ends a process the launch may still create.
var ErrLaunchPending = errors.New("launch did not return")

// A pending launch and any returned job remain owned independently of the main
// workload and caller deadline. Retries join this attempt, never rerun ExecStop.
type stopHelperWork struct {
	owner      runtimeIdentity
	invocation string
	unit       *unit.Unit
	main       runtime.Process
	ctx        context.Context
	cancel     context.CancelFunc
	launched   chan struct{} // closed once the native launch has returned
	done       chan struct{}
	err        error            // published by closing done
	process    runtime.Process  // manager mutex
	capture    *journal.Capture // published by closing done; retained until joined
	reserve    time.Duration
}

// shutdownStopOwner marks a context derived from this manager's shutdown pass.
type shutdownStopOwner struct{}

func shutdownStopContext(ctx context.Context, m *Manager) context.Context {
	return context.WithValue(ctx, shutdownStopOwner{}, m)
}

func (m *Manager) shutdownOwnsStop(ctx context.Context) bool {
	owner, _ := ctx.Value(shutdownStopOwner{}).(*Manager)
	return owner == m
}

func (m *Manager) acceptStopHelper(ctx context.Context, owner runtimeIdentity, u *unit.Unit, main runtime.Process, eligible bool, reserve time.Duration) (*stopHelperWork, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !owner.currentLocked(m) {
		return nil, false, fmt.Errorf("stop helper owner superseded")
	}
	rt := owner.record
	if rt.stopHelper != nil {
		return rt.stopHelper, false, nil
	}
	if !eligible || u == nil || u.Service == nil || len(u.Service.ExecStop) == 0 || rt.invocation == "" || rt.stopHelperAttempt == rt.invocation {
		return nil, false, nil
	}
	// The shutdown seal closes external admission, but its own stop pass still
	// runs ExecStop. Close's helper barrier ends every admission, also that one.
	if m.stopHelpersClosed || (m.closed && !m.shutdownOwnsStop(ctx)) {
		return nil, false, fmt.Errorf("manager is closing")
	}
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if len(m.stopHelpers) >= maxStopHelpers {
		return nil, false, fmt.Errorf("stop helper capacity %d exhausted", maxStopHelpers)
	}
	workCtx, cancel := context.WithCancel(ctx)
	h := &stopHelperWork{owner: owner, invocation: rt.invocation, unit: u, main: main, ctx: workCtx, cancel: cancel, launched: make(chan struct{}), done: make(chan struct{}), reserve: reserve}
	if m.stopHelpers == nil {
		m.stopHelpers = make(map[*stopHelperWork]struct{})
	}
	m.stopHelpers[h] = struct{}{}
	rt.stopHelper = h
	rt.stopHelperAttempt = rt.invocation
	rt.operations++
	rt.setCleanup(cleanupHelper, true)
	go m.executeStopHelper(h)
	return h, true, nil
}

func (m *Manager) publishStopHelperProcess(h *stopHelperWork, p runtime.Process) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h.process = p
}

func (m *Manager) releaseStopHelper(h *stopHelperWork, p runtime.Process, err error) {
	message := waitFailMessage(err)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, owned := m.stopHelpers[h]; !owned || h.process != p {
		return
	}
	if err != nil {
		h.owner.record.err = "stop helper cleanup: " + message
		return
	}
	h.process = nil
	delete(m.stopHelpers, h)
	rt := h.owner.record
	if rt.stopHelper == h {
		rt.stopHelper = nil
		rt.setCleanup(cleanupHelper, false)
	}
	rt.operations--
	if refused := rt.refusedRestart; refused != nil && refused.helper == h {
		rt.refusedRestart = nil
		if work := m.acceptRecoveryLocked(refused.request); work != nil {
			go m.runRecovery(work)
		} else {
			rt.settleEnd(m.now())
		}
	}
}

func (m *Manager) executeStopHelper(h *stopHelperWork) {
	defer close(h.done)
	defer h.cancel()
	svc := h.unit.Service
	inv := h.invocation + "-stop"
	env := journal.InjectEnv(unitEnv(svc), inv)
	// Never inherit an unrelated parent's MAINPID. No argv expansion or shell
	// is implied; cooperative scripts can read this environment variable.
	filtered := env[:0]
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if !strings.EqualFold(name, "MAINPID") {
			filtered = append(filtered, entry)
		}
	}
	env = filtered
	if h.main != nil && h.main.Alive() {
		env = append(env, "MAINPID="+strconv.Itoa(h.main.PID()))
	}
	// h.unit is the invocation's definition, so a reload that changed User=
	// still stops this invocation as the account it ran as. The helper joins
	// the account session of the invocation's process, which needs no logon,
	// domain controller or new profile keeper, also after a sign-out and while
	// Windows shuts down. The session outlasts whichever of the two ends
	// first. A completed RemainAfterExit oneshot owns no process and so no
	// session: its stop logs on as a start of the unit does.
	spec := runtime.StartSpec{Unit: h.owner.name, Type: unit.TypeOneshot, Argv: append([]string(nil), svc.ExecStop...), Dir: svc.WorkingDirectory, Env: env, Limits: runtime.JobLimitsFromSpec(svc), User: svc.User}
	if logon, _ := processLogon(h.main); logon != "" {
		spec.UserLogonOf = h.main
	} else if h.main == nil {
		spec.UserSession = svc.UserSession
	}
	launching := m.trackLaunchingJob(&spec, processOwner{unit: h.owner.name, invocation: h.invocation, stopHelper: true}, nil)
	p, launchErr := m.launch.Start(h.ctx, spec)
	close(h.launched)
	m.publishStopHelperProcess(h, p)
	m.untrackLaunchingJob(launching)
	var capture *journal.Capture
	if p != nil {
		capture = m.journal.AttachConcurrent(h.owner.name, p.PID(), inv, p.Stdout(), p.Stderr())
	}
	h.capture = capture
	var waitErr error
	if launchErr == nil && p != nil {
		waitErr = p.Wait(h.ctx)
	}
	if launchErr == nil && p == nil {
		launchErr = fmt.Errorf("launcher returned no stop helper")
	}
	cleanupCtx, cancel := m.clockTimeout(context.Background(), h.reserve)
	defer cancel()
	cleanupErr := m.stopProcessContext(cleanupCtx, p, h.reserve)
	if cleanupErr == nil && p != nil && p.Alive() {
		cleanupErr = fmt.Errorf("stop helper remains alive")
	}
	var captureErr error
	if cleanupErr == nil && !capture.WaitContext(cleanupCtx) {
		captureErr = fmt.Errorf("stop helper output finalization did not complete")
	}
	m.releaseStopHelper(h, p, errors.Join(cleanupErr, captureErr))
	h.err = errors.Join(launchErr, waitErr, cleanupErr, captureErr)
}

// joinStopHelpers ends the cancelled helpers and waits for them. A launch still
// inside the OS after closeLaunchGrace is left behind as ErrLaunchPending, and
// the helpers whose launch returned share one budget for their cleanup. What
// does not finish keeps its ownership record, so another Close joins it again.
func (m *Manager) joinStopHelpers(helpers []*stopHelperWork) error {
	if len(helpers) == 0 {
		return nil
	}
	grace := m.clock().Timer(closeLaunchGrace)
	defer grace.Stop()
	expired := false
	var result error
	var returned []*stopHelperWork
	for _, h := range helpers {
		if !expired {
			select {
			case <-h.launched:
			case <-grace.C():
				expired = true
			}
		}
		select {
		case <-h.launched:
			returned = append(returned, h)
		default:
			result = errors.Join(result, fmt.Errorf("%s: ExecStop %w", h.owner.name, ErrLaunchPending))
		}
	}
	for _, h := range returned {
		<-h.done // its own cleanup is bounded by the helper's reserve
	}
	ctx, cancel := m.clockTimeout(context.Background(), defaultStopTimeout)
	defer cancel()
	for _, h := range returned {
		m.mu.Lock()
		_, owned := m.stopHelpers[h]
		m.mu.Unlock()
		if !owned {
			continue // finished on its own meanwhile
		}
		if err := m.retryStopHelperCleanup(ctx, h, defaultStopTimeout); err != nil {
			result = errors.Join(result, fmt.Errorf("%s: ExecStop: %w", h.owner.name, err))
		}
	}
	return result
}

func (m *Manager) retryStopHelperCleanup(ctx context.Context, h *stopHelperWork, timeout time.Duration) error {
	m.mu.Lock()
	p := h.process
	m.mu.Unlock()
	err := m.stopProcessContext(ctx, p, timeout)
	if err == nil && p != nil && p.Alive() {
		err = fmt.Errorf("stop helper remains alive")
	}
	if err == nil && !h.capture.WaitContext(ctx) {
		err = fmt.Errorf("stop helper output finalization did not complete")
	}
	m.releaseStopHelper(h, p, err)
	return err
}

// A helper launch may ignore cancellation. Only this response wait is bounded;
// the worker retains its slot and late process until cleanup is confirmed.
func (m *Manager) cooperativeStop(ctx context.Context, owner runtimeIdentity, u *unit.Unit, main runtime.Process, eligible bool) error {
	total := m.remainingStopBudget(ctx, stopTimeout(u))
	reserve := stopForceReserve(total)
	if reserve <= 0 {
		return ctx.Err()
	}
	grace, cancel := m.clockTimeout(ctx, total-reserve)
	defer cancel()
	h, fresh, err := m.acceptStopHelper(grace, owner, u, main, eligible, reserve)
	if err != nil || h == nil {
		return err
	}
	select {
	case <-h.done:
		if !fresh {
			return m.retryStopHelperCleanup(ctx, h, m.remainingStopBudget(ctx, total))
		}
		if h.err != nil {
			return fmt.Errorf("ExecStop: %w", h.err)
		}
	case <-grace.Done():
		return fmt.Errorf("ExecStop cooperative deadline exceeded: %w", grace.Err())
	}
	if main != nil {
		_ = main.Wait(grace)
		if grace.Err() != nil {
			return fmt.Errorf("workload did not exit within cooperative deadline: %w", grace.Err())
		}
	}
	return nil
}
