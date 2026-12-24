package manager

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync/atomic"
	"time"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/journal"
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/unit"
)

// Shutdown stops units in reverse After=/Before= order, then the caller
// closes the daemon Job Object (DESIGN.md §42). Builtin shutdown.target
// is the stop-transaction root when it is loaded; active units are extra
// roots so winctl-started services go down even if they are not After=
// shutdown.target. Timers are disarmed first so they cannot fire during
// stop. Admission closes before the stop snapshot; accepted launches are
// included even before they publish a process, and new starts are rejected.
func (m *Manager) Shutdown(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// Close admission before taking the root snapshot. A launch may still be
	// inside the OS with no process reference/state yet; its operation keeps it
	// in the stop plan, which waits for adoption and confirmed cleanup.
	m.mu.Lock()
	m.sealShutdownLocked()
	m.mu.Unlock()
	for {
		var ownsPass atomic.Bool
		err := m.stops.wait(ctx, m.clock(), stopKey{shutdown: m}, 0, func() error {
			ownsPass.Store(true)
			return m.shutdownPass(ctx)
		})
		// A retry can first join an older pass whose caller expired while
		// native teardown was pending. Once joined, retry under this caller's
		// live context. A failure from our own pass is returned unchanged.
		if ctx.Err() == nil && !ownsPass.Load() && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			continue
		}
		return err
	}
}

// Caller holds m.mu. This decision performs no blocking native work.
func (m *Manager) sealShutdownLocked() {
	m.closed = true
	m.disarmAllTimersLocked()
	m.cancelOperationsLocked()
	m.signalStartCapacityLocked()
	for _, rt := range m.units {
		rt.stopping = true
		// Publish uncertainty before an outer deadline can return while the
		// stop pass is still blocked in a control/resource close.
		if rt.proc != nil || (rt.unit != nil && rt.state != core.Inactive && (scmServiceName(rt.ownedUnit()) != "" || scheduledTaskName(rt.ownedUnit()) != "")) {
			rt.setCleanup(cleanupWorkload, true)
		}
		if rt.startCancel != nil {
			rt.startCancel()
		}
		rt.cancelRestart()
	}
}

// A shutdown pass can be inside an uncancellable listener/scheduler close.
// Callers retain one pass after their deadline and join it on retry.
func (m *Manager) shutdownPass(ctx context.Context) error {
	m.mu.Lock()
	g, planErr := m.stopGraphLocked()
	roots := m.shutdownRootsLocked()
	m.mu.Unlock()
	if m.engine != nil {
		m.engine.Stop()
	}
	if planErr != nil {
		return planErr
	}
	if g == nil || len(roots) == 0 {
		return ctx.Err()
	}

	// Each stop publishes its own generation-checked outcome. The graph's
	// historical summary must not overwrite a later lifecycle operation.
	// The seal rejects external stop-helper admission; this pass owns ExecStop.
	plan, err := g.PlanShutdown(roots...)
	if err != nil {
		return errors.Join(err, ctx.Err())
	}
	m.warnStopConflict(plan)
	launches, cancel := m.clockTimeout(ctx, closeLaunchGrace)
	defer cancel()
	run, err := plan.ExecuteStop(shutdownStopContext(ctx, m), core.StopFunc(func(ctx context.Context, name string) error {
		return m.stopUnitForShutdown(ctx, launches, name)
	}))
	return errors.Join(unitStopErrors(run, err), ctx.Err())
}

// stopUnitForShutdown stops one unit, but does not wait for a start that the
// seal cancelled and that is still inside the OS when launches ends: the
// Windows call that creates a process as another account can block for good
// while Windows shuts down.
func (m *Manager) stopUnitForShutdown(ctx, launches context.Context, name string) error {
	unlock, err := m.ops.lockContext(launches, name)
	if err == nil {
		unlock()
	} else if ctx.Err() == nil && m.abandonLaunchInFlight(name) {
		// Not ErrLaunchPending itself: the launch may still return before
		// Close, which alone decides whether one was left behind.
		return errors.New(ErrLaunchPending.Error())
	}
	return m.stopUnitCtx(ctx, name)
}

// abandonLaunchInFlight reports whether a cancelled start still holds the unit
// without having a process, and marks it for Close. A start that has one is
// ending it, which takes at most TimeoutStopSec; after the seal it launches
// nothing any more. A service or task that Windows runs is never abandoned: the
// daemon job does not hold it, so only its stop ends it.
func (m *Manager) abandonLaunchInFlight(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := m.units[name]
	if rt == nil || rt.proc != nil || rt.nativeTarget() || (rt.startCancel == nil && !rt.launchAbandoned) {
		return false
	}
	rt.launchAbandoned = true
	return true
}

// unitStopErrors names every unit that failed to stop. The error of the stop
// transaction itself is only that of its first failed root, so it is nil when
// only dependent units failed.
func unitStopErrors(run *core.Run, err error) error {
	if run == nil || len(run.Errors) == 0 {
		return err
	}
	var failed []string
	for name, unitErr := range run.Errors {
		if unitErr != nil {
			failed = append(failed, name)
		}
	}
	slices.Sort(failed)
	var errs []error
	for _, name := range failed {
		errs = append(errs, fmt.Errorf("%s: %w", name, run.Errors[name]))
	}
	return errors.Join(errs...)
}

func (m *Manager) shutdownRootsLocked() []string {
	seen := make(map[string]struct{})
	var roots []string
	add := func(name string) {
		name = core.NormalizeName(name)
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		if _, ok := m.units[name]; !ok {
			return
		}
		seen[name] = struct{}{}
		roots = append(roots, name)
	}
	add(ShutdownTarget)
	for name, rt := range m.units {
		if rt != nil && rt.state != core.Inactive {
			add(name)
		}
		if rt != nil && (rt.proc != nil || rt.operations != 0 || rt.cleanupPending()) {
			add(name)
		}
	}
	return roots
}

func (m *Manager) stopTransaction(ctx context.Context, name string) (*protocol.UnitResult, error) {
	m.mu.Lock()
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return nil, protocol.ErrFailed(err.Error())
	}
	g := m.graph
	if _, ok := m.units[name]; !ok {
		m.mu.Unlock()
		return nil, protocol.ErrNotFound(name)
	}
	if g == nil {
		m.mu.Unlock()
		return nil, protocol.ErrFailed("no units loaded")
	}
	limit := m.cfg.MaxStopTransactions
	if limit == 0 {
		limit = DefaultMaxStopTransactions
	}
	if m.activeStops >= limit {
		m.mu.Unlock()
		return nil, protocol.ErrFailed("stop transaction capacity exhausted")
	}
	g, err := m.stopGraphLocked()
	if err != nil {
		m.mu.Unlock()
		return nil, protocol.ErrFailed(err.Error())
	}
	plan, err := g.PlanStop(name)
	if err != nil {
		m.mu.Unlock()
		return nil, protocol.ErrFailed(err.Error())
	}
	m.warnStopConflict(plan)
	m.activeStops++
	m.disarmStopScopeLocked(plan)
	var retained []*unitRuntime
	for _, member := range plan.Units() {
		if rt := m.units[member]; rt != nil {
			rt.operations++
			retained = append(retained, rt)
		}
	}
	operationID := m.beginOperationLocked(name, protocol.MethodStop, nil, plan.Units())
	flight := &startFlight{id: operationID, done: make(chan struct{})}
	task := m.beginOperationTaskLocked(flight, m.operationTimeoutLocked(nil, plan), nil)
	m.mu.Unlock()
	go func() {
		result, err := m.executeStopOperation(task.ctx, name, plan)
		m.finishOperationTask(name, task, result, err, func() {
			m.activeStops--
			for _, rt := range retained {
				rt.operations--
			}
		})
	}()
	return flight.wait(ctx)
}

func (m *Manager) executeStopOperation(ctx context.Context, name string, plan *core.Transaction) (*protocol.UnitResult, error) {
	run, err := plan.ExecuteStop(ctx, core.StopFunc(m.stopAcceptedUnitCtx))
	err = unitStopErrors(run, err)
	message := waitFailMessage(err)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		return &protocol.UnitResult{
			Unit:        name,
			ActiveState: m.stateOfLocked(name).String(),
			Error:       message,
		}, protocol.ErrFailed(message)
	}
	return &protocol.UnitResult{Unit: name, ActiveState: m.stateOfLocked(name).String()}, nil
}

func (m *Manager) stopUnitCtx(ctx context.Context, name string) error {
	_, err := m.stopUnitWithContext(ctx, name)
	return err
}

func (m *Manager) stopUnit(name string) (*protocol.UnitResult, error) {
	return m.stopUnitWithContext(context.Background(), name)
}

func (m *Manager) stopUnitWithContext(ctx context.Context, name string) (*protocol.UnitResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if norm, nerr := requireUnit(name); nerr == nil {
		name = norm
		// Set stopping before ops.lock so Type=notify waitReady
		// (which holds that lock until READY=1 or TimeoutStartSec)
		// can return. Otherwise Stop waits for waitReady and
		// waitReady waits for stopping — a deadlock on a fake
		// clock that never Advances TimeoutStartSec.
		m.mu.Lock()
		m.disarmStartLocked(name)
		m.mu.Unlock()
	}

	return m.stopAcceptedUnit(ctx, name)
}

func (m *Manager) stopAcceptedUnitCtx(ctx context.Context, name string) error {
	_, err := m.stopAcceptedUnit(ctx, name)
	return err
}

// The transaction already disarmed its entire scope at admission. Do not bump
// the epoch again when an ordered member reaches its gate: that would invalidate
// newer requests and the restart's own captured start intent.
func (m *Manager) stopAcceptedUnit(ctx context.Context, name string) (*protocol.UnitResult, error) {
	unlock, lockErr := m.ops.lockContext(ctx, name)
	if lockErr != nil {
		return nil, lockErr
	}
	released := false
	release := func() {
		if !released {
			released = true
			unlock()
		}
	}
	defer release()
	return m.stopUnitAfterLock(ctx, name, release)
}

// Caller owns the unit gate; release is idempotent and runs before journal waits.
func (m *Manager) stopUnitAfterLock(ctx context.Context, name string, release func()) (*protocol.UnitResult, error) {
	effect, err := m.acceptStopCleanup(name)
	if err != nil {
		return nil, err
	}
	defer m.releaseStopCleanup(effect)
	name = effect.owner.name
	proc, stopOwner, wdCancel := effect.process, effect.owner, effect.cancel
	timeout := stopTimeout(effect.unit)
	ctx, cancelBudget := m.clockTimeout(ctx, timeout)
	defer cancelBudget()
	kind := effect.unit.Kind
	scmName, taskName := scmServiceName(effect.unit), scheduledTaskName(effect.unit)

	if wdCancel != nil {
		wdCancel()
	}
	helperErr := m.cooperativeStop(ctx, stopOwner, effect.unit, proc, effect.stopEligible)

	if kind == unit.KindTimer && m.engine != nil {
		m.disarmTimer(stopOwner)
	}
	var stopErr, hubErr error
	if kind == unit.KindRegistry || kind == unit.KindEventLog || kind == unit.KindPath {
		hubErr = m.disarmHubContext(ctx, name, timeout)
	}
	if scmName != "" {
		ctx, cancel := m.clockTimeout(ctx, timeout)
		stopErr = m.stopSCM(ctx, scmName, timeout)
		cancel()
	} else if taskName != "" {
		ctx, cancel := m.clockTimeout(ctx, timeout)
		stopErr = m.stopTask(ctx, taskName, timeout)
		cancel()
	} else if proc != nil {
		stopErr = m.stopProcessContext(ctx, proc, timeout)
		m.sawExit(name, proc)
		if stopErr == nil && proc.Alive() {
			stopErr = fmt.Errorf("process remains alive after stop")
		}
	}
	// Publish uncertainty before releasing the operation lock: a queued Start
	// must not replace a process whose termination has not been confirmed.
	m.applyStopCleanup(workloadCleanup{owner: stopOwner, process: proc, err: stopErr})
	notifyErr := m.closeNotifyContext(ctx, name, timeout)
	stopErr = errors.Join(stopErr, notifyErr, hubErr, helperErr)
	m.noteStop(effect, stopErr)
	// Release the per-unit op lock before journal.Wait so a hung
	// capture cannot block later Start/Stop (issue #68). A start that follows
	// attaches its own output, so take that of this invocation first.
	output := m.mainOutput(name)
	release()
	journalErr := m.waitOutput(ctx, output, timeout)
	stopErr = errors.Join(stopErr, journalErr, ctx.Err())

	return m.applyStopCompletion(stopCompletion{owner: stopOwner, process: proc, err: stopErr})
}

// mainOutput is the output of a unit's main process at one moment. The unit
// gate keeps a start from replacing it.
type mainOutput struct {
	name       string
	record     *unitRuntime
	generation uint64
	capture    *journal.Capture // the record's own, nil once it was completed
	stream     *journal.Capture // what to wait for
}

func (m *Manager) mainOutput(name string) mainOutput {
	output := mainOutput{name: name}
	if m == nil || m.journal == nil {
		return output
	}
	m.mu.Lock()
	if output.record = m.units[name]; output.record != nil {
		output.capture, output.generation = output.record.capture, output.record.gen
	}
	m.mu.Unlock()
	if output.stream = output.capture; output.stream == nil {
		output.stream = m.journal.MainCapture(name)
	}
	return output
}

func (m *Manager) waitJournalContext(ctx context.Context, name string, timeout time.Duration) error {
	return m.waitOutput(ctx, m.mainOutput(name), timeout)
}

func (m *Manager) waitOutput(ctx context.Context, output mainOutput, timeout time.Duration) error {
	if output.stream == nil {
		return nil
	}
	ctx, cancel := m.clockTimeout(ctx, timeout)
	defer cancel()
	complete := output.stream.WaitContext(ctx)
	m.publishJournalCompletion(output.name, output.record, output.capture, output.generation, complete)
	if !complete {
		log.Printf("winunitd: %s: journal wait exceeded TimeoutStopSec", output.name)
		err := ctx.Err()
		if err == nil {
			err = context.DeadlineExceeded
		}
		return fmt.Errorf("journal finalization did not complete: %w", err)
	}
	return nil
}
