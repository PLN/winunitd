package manager

import (
	"context"
	"errors"
	"time"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/unit"
)

// startCompletion is the outcome of a member that never reached a launch.
type startCompletion struct {
	name string
	plan *plannedStart
	err  error
}

// Jobs blocked by dependencies or cancellation never acquire a unit gate.
// Their accepted record/generation must still match at event delivery.
func (m *Manager) applyStartRejection(event startCompletion) {
	// Adapter errors may format native resources or implement arbitrary Is/As
	// methods. Observe them before entering decision serialization.
	message, skipped := waitFailMessage(event.err), errors.Is(event.err, core.ErrSkipped)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rejectStartLocked(event.name, event.plan, message, skipped)
}

// rejectStartLocked publishes a start that was refused before it could launch.
// Only an idle unit takes the outcome: anything that runs, starts, stops or
// waits for its restart has an owner that a refused start says nothing about.
func (m *Manager) rejectStartLocked(name string, planned *plannedStart, message string, skipped bool) {
	if planned.completed {
		return
	}
	planned.completed = true
	rt := planned.record
	if m.closed || m.units[name] != rt || rt.gen != planned.gen || rt.stopEpoch != planned.stopEpoch ||
		(planned.origin != nil && !planned.origin.validLocked(m)) {
		return
	}
	if skipped {
		// The condition that skips this start holds for the restart too.
		if rt.sub == core.SubAutoRestart || rt.refusedRestart != nil {
			rt.endLoop(m.now())
		}
		rt.disarmRestart()
	}
	if (rt.state != core.Inactive && rt.state != core.Failed) || rt.proc != nil || rt.cleanupPending() {
		return
	}
	if skipped {
		rt.publishStartOutcome(core.Inactive)
	} else {
		rt.publishStartOutcome(core.Failed)
	}
	rt.err = message
	if !rt.stopping {
		m.queueBoundStopsLocked(name)
	}
}

type stopCompletion struct {
	owner   runtimeIdentity
	process runtime.Process
	err     error
}

// Workload result excludes notification/watch errors; those exact-handle
// decisions retain their own cleanup authority.
type workloadCleanup struct {
	owner   runtimeIdentity
	process runtime.Process
	err     error
}

// Cleanup ownership is published before releasing the unit gate; journal
// draining may finish later, after another operation has acquired that gate.
func (m *Manager) applyStopCleanup(event workloadCleanup) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := m.units[event.owner.name]
	if !event.owner.currentLocked(m) || !rt.sameOp(event.owner.gen, event.process) {
		return
	}
	rt.setCleanup(cleanupWorkload, event.err != nil)
	if event.err == nil && rt.proc == event.process {
		rt.proc = nil
		if !rt.cleanupPending() {
			rt.invocationUnit = nil
		}
	}
}

func (m *Manager) applyStopCompletion(event stopCompletion) (*protocol.UnitResult, error) {
	message := waitFailMessage(event.err)
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := m.units[event.owner.name]
	if event.owner.currentLocked(m) && rt.sameOp(event.owner.gen, event.process) {
		if event.err != nil {
			if rt.step(core.EventStartFailed) {
				rt.err = message
			}
		} else {
			rt.step(core.EventStopFinished)
			rt.health, rt.probeFailures = "unknown", 0
		}
	}
	active := core.Inactive.String()
	if rt != nil {
		active = rt.state.String()
	} else if event.err != nil {
		active = core.Failed.String()
	}
	result := &protocol.UnitResult{Unit: event.owner.name, ActiveState: active}
	// A newer operation owns current state, but cannot change this operation's
	// outcome. In particular, a successful retry must not erase an earlier error.
	if event.err != nil {
		result.Error = message
		return result, protocol.ErrFailed(message)
	}
	return result, nil
}

// processExitCompletion reports an observed exit after owned process/job
// cleanup succeeded. It carries the captured policy, never a later reload.
type processExitCompletion struct {
	owner      runtimeIdentity
	process    runtime.Process // to release; nil when it already was
	cleanupErr error           // process is not confirmed gone
	service    *unit.ServiceSpec
	waitErr    error
	helperErr  error // counts as a failed exit for Restart=
	limitHit   bool
	faults     string // what went wrong after the exit, for status
}

// message is the main process result as status shows it.
func (e processExitCompletion) message() string {
	switch {
	case e.limitHit:
		var st *runtime.ExitStatus
		if errors.As(e.waitErr, &st) {
			return joinDetail(core.ReasonResourceLimit, st.Error())
		}
		return core.ReasonResourceLimit
	case e.waitErr == nil:
		return "exit status 0"
	}
	return e.waitErr.Error()
}

// applyProcessExit is a serialized lifecycle decision. The worker completes
// blocking cleanup before delivery; delayed events must match the exact owner.
// It releases the process, publishes the exit and reserves the restart in one
// step, so the unit never shows active without its process.
func (m *Manager) applyProcessExit(event processExitCompletion) *acceptedRecovery {
	kind := classifyWait(errors.Join(event.waitErr, event.helperErr))
	message := event.message()
	if event.limitHit {
		kind = core.ExitResourceLimit
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := m.units[event.owner.name]
	if !event.owner.currentLocked(m) {
		return nil
	}
	if event.process != nil && rt.proc != event.process {
		return nil
	}
	signedOut := rt.sessionEnded && !event.limitHit
	if signedOut {
		// Killed because its session signed out before it was active.
		kind, message = core.ExitFailure, sessionEndReason(rt.invocationSession)
	}
	// Before the returns below: also an exit whose cleanup is pending is one.
	rt.noteEnd(m.now(), endVerb(event.limitHit || signedOut), joinDetail(message, event.faults))
	defer rt.settleEnd(m.now())
	svc := event.service
	completed := svc != nil && svc.Type == unit.TypeOneshot && svc.RemainAfterExit && kind == core.ExitSuccess
	restart := svc != nil && !completed && core.ShouldRestart(svc.Restart, kind)
	request := recoveryRequest{owner: event.owner, delay: restartDelay(svc)}
	if event.process != nil && !m.releaseExitedProcessLocked(event, joinDetail(message, event.faults)) {
		if restart {
			rt.rememberRestart(request)
		}
		return nil
	}
	if completed {
		return nil
	}
	if !rt.stopping {
		// A start without After may have completed while peer cleanup was
		// blocked. Reconcile it before the exit is published as well.
		m.queueBoundStopsLocked(event.owner.name)
	}
	if rt.step(core.EventMainExited) {
		rt.err = joinDetail(message, event.faults)
	}
	if !restart {
		return nil
	}
	return m.acceptRecoveryLocked(request)
}

// watchdogEffect is an accepted cleanup instruction. The worker only performs
// I/O against these captured resources and reports the result back.
type watchdogEffect struct {
	owner        runtimeIdentity
	unit         *unit.Unit
	process      runtime.Process
	cancel       context.CancelFunc
	stopEligible bool
	kind         core.ExitKind // what Restart= decides on
	cause        string        // names the cleanup in its errors
	reason       string        // why the invocation ends, for status
}

type watchdogCleanup struct {
	effect *watchdogEffect
	err    error  // the process is not confirmed gone
	faults string // everything that went wrong, for status
}

// Called after acquiring the unit gate; a queued timeout revalidates its owner.
func (m *Manager) acceptWatchdogFailure(owner runtimeIdentity) *watchdogEffect {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := m.units[owner.name]
	if !owner.currentLocked(m) || rt.stopping || m.closed || rt.cleanupPending() {
		return nil
	}
	stopEligible := rt.state == core.Active
	if !rt.step(core.EventWatchdogFailed) {
		return nil
	}
	m.queueBoundStopsLocked(owner.name)
	rt.health = "unhealthy"
	reason := "watchdog timed out"
	rt.err = reason
	rt.terminated = true
	effect := &watchdogEffect{owner: owner, unit: rt.ownedUnit(), process: rt.proc, cancel: rt.watchdog, stopEligible: stopEligible, kind: core.ExitWatchdog, cause: "watchdog", reason: reason}
	rt.setCleanup(cleanupWorkload, effect.process != nil)
	rt.watchdog = nil
	return effect
}

// Cleanup can release only its exact invocation; recovery checks the same owner
// again after the worker releases the unit gate.
func (m *Manager) applyWatchdogCleanup(event watchdogCleanup) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	owner, proc := event.effect.owner, event.effect.process
	rt := m.units[owner.name]
	if !owner.currentLocked(m) || !rt.sameOp(owner.gen, proc) {
		return false
	}
	rt.err = joinDetail(event.effect.reason, event.faults)
	rt.noteEnd(m.now(), endVerb(true), rt.err)
	if event.err != nil {
		return false
	}
	rt.proc = nil
	rt.setCleanup(cleanupWorkload, false)
	rt.terminated = false
	if !rt.cleanupPending() {
		return true
	}
	if u := event.effect.unit; u != nil && u.Service != nil && core.ShouldRestart(u.Service.Restart, event.effect.kind) {
		rt.rememberRestart(recoveryRequest{owner: owner, delay: restartDelay(u.Service)})
	}
	return false
}

// processExitEffect captures cleanup policy before the worker leaves the
// lifecycle decision. Reload cannot retarget its resources or recovery policy.
type processExitEffect struct {
	owner        runtimeIdentity
	unit         *unit.Unit
	process      runtime.Process
	cancel       context.CancelFunc
	stopEligible bool
}

func (m *Manager) acceptProcessExitCleanup(name string, proc runtime.Process) *processExitEffect {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := m.units[name]
	if rt == nil || rt.proc != proc {
		return nil
	}
	if !rt.stopping && !rt.terminated {
		m.queueBoundStopsLocked(name)
	}
	if rt.cleanupPending() {
		// A stale watcher must not repeat completed cleanup. An uncertain stop
		// keeps its resource owner even when the main process has exited, but
		// then nothing else tells of that exit. An active unit is being stopped.
		if rt.state != core.Active {
			rt.noteExit(m.now())
			rt.settleEnd(m.now())
		}
		return nil
	}
	effect := &processExitEffect{
		owner: runtimeIdentity{name: name, record: rt, gen: rt.gen},
		unit:  rt.ownedUnit(), process: proc, cancel: rt.watchdog,
		stopEligible: rt.state == core.Active,
	}
	rt.setCleanup(cleanupWorkload, true)
	rt.terminated = false
	rt.watchdog = nil
	return effect
}

// releaseExitedProcessLocked reports whether the unit is free for its next
// invocation. If not, it has failed with the given detail.
func (m *Manager) releaseExitedProcessLocked(event processExitCompletion, detail string) bool {
	rt := event.owner.record
	if event.cleanupErr == nil {
		rt.proc = nil
		rt.setCleanup(cleanupWorkload, false)
	}
	if rt.cleanupPending() {
		if rt.state != core.Failed {
			rt.step(core.EventStartFailed)
		}
		rt.err = detail
		if !rt.stopping {
			m.queueBoundStopsLocked(event.owner.name)
		}
		return false
	}
	rt.health, rt.probeFailures = "unknown", 0
	return true
}

// Accept stop precedence for the complete captured scope before dispatching any
// teardown worker. Ordered members cannot recover while an earlier stop waits.
func (m *Manager) disarmStopScopeLocked(plan *core.Transaction) {
	for _, name := range plan.Units() {
		m.disarmStartLocked(name)
	}
}

func (m *Manager) disarmStartLocked(name string) {
	if rt := m.units[name]; rt != nil {
		now := m.now()
		rt.endLoop(now)
		if rt.sub == core.SubAutoRestart {
			rt.note(now, stopRequested)
		}
		rt.stopping = true
		rt.stopEpoch++
		m.signalStartCapacityLocked()
		if rt.startCancel != nil {
			rt.startCancel()
		}
		rt.disarmRestart()
	}
}

// stopEffect retains the runtime record and captured invocation definition for
// the entire native cleanup and journal wait. The worker does not choose policy.
type stopEffect struct {
	owner        runtimeIdentity
	unit         *unit.Unit
	process      runtime.Process
	cancel       context.CancelFunc
	stopEligible bool
}

func (m *Manager) acceptStopCleanup(name string) (*stopEffect, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt, err := m.lookup(name)
	if err != nil {
		return nil, err
	}
	rt.operations++
	rt.stopping = true
	rt.gen++
	effect := &stopEffect{
		owner: runtimeIdentity{name: rt.unit.Name, record: rt, gen: rt.gen},
		unit:  rt.ownedUnit(), process: rt.proc, cancel: rt.watchdog,
		stopEligible: rt.state == core.Active,
	}
	rt.disarmRestart()
	rt.watchdog = nil
	rt.step(core.EventStopRequested)
	if rt.proc != nil || scmServiceName(effect.unit) != "" || scheduledTaskName(effect.unit) != "" {
		rt.setCleanup(cleanupWorkload, true)
	}
	rt.setCleanup(cleanupNotify, rt.notify != nil)
	rt.setCleanup(cleanupWatch, rt.hub != nil)
	rt.err = ""
	return effect, nil
}

func (m *Manager) releaseStopCleanup(effect *stopEffect) {
	m.mu.Lock()
	defer m.mu.Unlock()
	effect.owner.record.operations--
}

// A stop retry may change the operation generation while joining the same
// native close. Handle completion therefore matches the exact retained handle.
type notifyCleanup struct {
	name   string
	notify *notifyRuntime
	err    error
}

func (m *Manager) acceptNotifyCleanup(name string) *notifyRuntime {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rt := m.units[name]; rt != nil && rt.notify != nil {
		rt.setCleanup(cleanupNotify, true)
		return rt.notify
	}
	return nil
}

func (m *Manager) applyNotifyCleanup(event notifyCleanup) {
	message := waitFailMessage(event.err)
	m.mu.Lock()
	defer m.mu.Unlock()
	if rt := m.units[event.name]; rt != nil && rt.notify == event.notify {
		if event.err == nil {
			rt.notify = nil
			rt.setCleanup(cleanupNotify, false)
		} else {
			rt.setCleanup(cleanupNotify, true)
			rt.err = "notification cleanup: " + message
		}
	}
}

type hubCleanup struct {
	name string
	hub  *watchRuntime
	err  error
}

func (m *Manager) applyHubCleanup(event hubCleanup) {
	message := waitFailMessage(event.err)
	m.mu.Lock()
	defer m.mu.Unlock()
	if rt := m.units[event.name]; rt != nil && rt.hub == event.hub {
		if event.err == nil {
			rt.hub = nil
			rt.setCleanup(cleanupWatch, false)
		} else {
			rt.setCleanup(cleanupWatch, true)
			rt.err = "watch cleanup: " + message
		}
	}
}

// Recovery admission decides eligibility and installs cancellation before the
// worker waits. Delay and launch never run inside this lifecycle decision.
type acceptedRecovery struct {
	context.Context
	cancel context.CancelFunc
	delay  time.Duration
	owner  runtimeIdentity
}

func (m *Manager) acceptRecovery(request recoveryRequest) *acceptedRecovery {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.acceptRecoveryLocked(request)
}

// acceptRecoveryLocked moves an ended unit to its restart wait. The caller must
// run the returned work; without it the unit keeps the outcome it already has.
func (m *Manager) acceptRecoveryLocked(request recoveryRequest) *acceptedRecovery {
	owner := request.owner
	rt := m.units[owner.name]
	if m.closed || m.cfg.AdmissionHold != "" || !owner.currentLocked(m) || rt.stopping || rt.unavailable || rt.restartBlocked() || rt.proc != nil {
		return nil
	}
	if rt.sub == core.SubAutoRestart && rt.restartCancel != nil && rt.restartGeneration == rt.gen {
		return nil // the same invocation already owns its recovery wait
	}
	if m.startLimitHitLocked(rt) {
		m.failStartLimitLocked(rt)
		return nil
	}
	// The error stays: status shows during the wait why the unit restarts.
	if !rt.step(core.EventAutoRestart) {
		return nil
	}
	m.queueBoundStopsLocked(owner.name)
	if rt.stopping {
		rt.disarmRestart()
		return nil // a dependency cycle included the recovering peer
	}
	ctx, cancel := context.WithCancel(context.Background())
	rt.cancelRestart()
	rt.restartCancel = cancel
	rt.restartGeneration = rt.gen
	delay := request.delay
	if u := rt.ownedUnit(); u != nil && u.Service != nil && u.Service.RestartBackoff == "exponential" {
		delay = cappedRestartDelay(restartDelay(u.Service), u.Service.RestartMaxDelaySec, rt.restartAttempt)
	}
	if rt.restartAttempt < 64 {
		rt.restartAttempt++
	}
	rt.restartDelay = delay
	rt.noteRestart(m.now(), delay)
	return &acceptedRecovery{Context: ctx, cancel: cancel, delay: delay, owner: owner}
}

func (m *Manager) acceptWatchdog(name string, gen uint64, cancel context.CancelFunc) (runtimeIdentity, context.CancelFunc, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := m.units[name]
	if rt == nil || m.closed || rt.stopping || rt.gen != gen {
		return runtimeIdentity{}, nil, false
	}
	previous := rt.watchdog
	rt.watchdog = cancel
	return runtimeIdentity{name: name, record: rt, gen: gen}, previous, true
}

func (m *Manager) detachWatchdog(name string) context.CancelFunc {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rt := m.units[name]; rt != nil {
		cancel := rt.watchdog
		rt.watchdog = nil
		return cancel
	}
	return nil
}

func (m *Manager) retainNotifyDisposal(nrt *notifyRuntime) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rt := m.units[nrt.name]; rt != nil && rt.notify == nil && !m.closed {
		rt.notify = nrt
		return true
	}
	m.closePending = append(m.closePending, unitTeardown{notify: nrt})
	return false
}

func (m *Manager) applyPendingNotifyCleanup(nrt *notifyRuntime, err error) {
	if err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.closePending[:0]
	for _, td := range m.closePending {
		if td.notify != nrt {
			kept = append(kept, td)
		}
	}
	m.closePending = kept
}
