package manager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/unit"
)

type launchObservation struct {
	record         *unitRuntime
	process        runtime.Process
	alive          bool
	sessionMissing bool // RequiresInteractiveSession= is not met
}

type launchEffect struct {
	owner        runtimeIdentity
	unit         *unit.Unit
	revision     string
	previous     runtime.Process
	previousUnit *unit.Unit
	planned      *plannedStart   // nil for a restart by Restart=
	operation    context.Context // the accepted operation, or the restart worker
	ctx          context.Context // ends with operation, and by stop, shutdown and close through startCancel
	recovery     bool            // by Restart=
	triggered    bool            // by a timer or a watch
}

func (e *launchEffect) native() bool {
	return scmServiceName(e.unit) != "" || scheduledTaskName(e.unit) != "" ||
		e.unit.Service.Type == unit.TypeSCM || e.unit.Service.Type == unit.TypeScheduledTask
}

// launchResult is what an adapter saw of one attempt. The zero value is a
// success without a process.
type launchResult struct {
	process   runtime.Process // adopted by this attempt
	ended     bool            // process is confirmed gone and can be released
	completed bool            // a oneshot has done its work, or a scheduled task has already ended
	err       error           // why the start failed
	detail    string          // err as status shows it, or how a scheduled task ended
	retry     bool            // Restart= may repeat the attempt
	kind      core.ExitKind   // what Restart= decides on
}

func (r launchResult) retryable() launchResult {
	r.retry, r.kind = true, core.ExitFailure
	return r
}

// launchFault is something that went wrong next to the main cause.
type launchFault struct {
	label string
	err   error
}

func faultDetail(faults ...launchFault) string {
	var parts []string
	for _, f := range faults {
		if f.err == nil {
			continue
		}
		text := f.err.Error()
		if f.label != "" && !strings.HasPrefix(text, f.label) {
			text = f.label + ": " + text
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, "; ")
}

// joinDetail keeps the main cause first, so that a later cleanup problem never
// replaces the reason of a failure. core.StatusReason reads the first part.
func joinDetail(cause, faults string) string {
	if cause == "" || faults == "" {
		return cause + faults
	}
	return cause + "; " + faults
}

// reportLaunch renders the errors of an attempt outside the lifecycle mutex.
// Without a cause and faults the attempt succeeded.
func reportLaunch(cause error, faults ...launchFault) launchResult {
	errs := []error{cause}
	for _, f := range faults {
		errs = append(errs, f.err)
	}
	return launchResult{err: errors.Join(errs...), detail: joinDetail(waitFailMessage(cause), faultDetail(faults...))}
}

// launchDefinition selects what the next invocation runs: the accepted plan's
// definition, or for a restart the one the unit last ran.
func (rt *unitRuntime) launchDefinition(planned *plannedStart, recovery bool) *unit.Unit {
	if planned != nil {
		return planned.unit
	}
	if recovery {
		return rt.ownedUnit()
	}
	return rt.unit
}

// acceptLaunch admits one start or settles its refusal. A nil effect without an
// error means that there is nothing to do.
func (m *Manager) acceptLaunch(ctx context.Context, name string, planned *plannedStart, recovery *runtimeIdentity, observation launchObservation) (*launchEffect, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if recovery != nil && (ctx.Err() != nil || !recovery.currentLocked(m)) {
		return nil, nil // whatever cancelled or replaced the wait owns the unit
	}
	effect, err := m.admitLaunchLocked(ctx, name, planned, recovery != nil, observation)
	switch {
	case effect != nil:
	case recovery != nil:
		m.settleRecoveryLocked(recovery.record, err)
	case planned != nil && err == nil:
		planned.completed = true
	case planned != nil:
		m.rejectStartLocked(name, planned, err.Error(), err == core.ErrSkipped)
	}
	return effect, err
}

func (m *Manager) admitLaunchLocked(ctx context.Context, name string, planned *plannedStart, recovery bool, observation launchObservation) (*launchEffect, error) {
	if m.closed {
		return nil, fmt.Errorf("manager is shutting down or closed")
	}
	// Start admission already refuses a held manager; no launch path may
	// bypass it, including recovery of work accepted before the hold.
	if m.cfg.AdmissionHold != "" {
		return nil, fmt.Errorf("admission is held: %s", m.cfg.AdmissionHold)
	}
	rt := m.units[name]
	if rt == nil {
		return nil, fmt.Errorf("unit %q is not loaded", name)
	}
	if recovery && rt.stopping {
		return nil, nil
	}
	if planned != nil && ctx.Err() != nil {
		return nil, fmt.Errorf("start canceled: %w", ctx.Err())
	}
	if planned != nil && (planned.record != rt || planned.stopEpoch != rt.stopEpoch || (planned.origin != nil && !planned.origin.validLocked(m))) {
		return nil, fmt.Errorf("unit %q start superseded by stop", name)
	}
	if rt.restartBlocked() || (!recovery && rt.cleanupPending()) {
		return nil, fmt.Errorf("unit %q termination is unconfirmed; retry stop before starting", name)
	}
	// Bump gen only for a real launch. A redundant Start on a live
	// process must not invalidate the running watchdog (issue #23).
	if rt != observation.record || rt.proc != observation.process {
		return nil, fmt.Errorf("launch observation superseded")
	}
	// Different transaction roots can share a oneshot prerequisite. The unit
	// gate waits for its completion; do not turn that wait into a queued rerun.
	if planned != nil && planned.unit.Service != nil && planned.unit.Service.Type == unit.TypeOneshot && planned.revision == rt.invocationRevision && (planned.joiningOneshot || planned.gen != rt.gen) {
		if _, restart := planned.origin.(*restartOrigin); !restart {
			switch rt.state {
			case core.Inactive, core.Active:
				return nil, nil
			case core.Failed:
				return nil, fmt.Errorf("shared oneshot failed: %s", rt.err)
			default:
				return nil, fmt.Errorf("shared oneshot is recovering; retry start after completion")
			}
		}
	}
	if observation.alive {
		return nil, nil
	}
	// A retained successful oneshot is already started even without a process.
	// Reload changes the next invocation, not the completed one's policy.
	owned := rt.ownedUnit()
	if rt.state == core.Active && owned != nil && owned.Service != nil && owned.Service.Type == unit.TypeOneshot && owned.Service.RemainAfterExit {
		return nil, nil
	}
	if rt.unavailable {
		return nil, fmt.Errorf("unit %q has no valid configuration; reload a valid unit before starting", name)
	}
	definition, revision := rt.launchDefinition(planned, recovery), rt.configRevision
	if planned != nil {
		revision = planned.revision
	} else if recovery && rt.invocationUnit != nil {
		revision = rt.invocationRevision
	}
	if definition == nil {
		return nil, fmt.Errorf("unit %q is not loaded", name)
	}
	if observation.sessionMissing || !m.boundPeersActiveLocked(definition) {
		return nil, core.ErrSkipped
	}
	// Native start failures can still leave an external resource running. Do
	// not abandon its identity when an explicit start adopts a reloaded unit.
	if !recovery && rt.invocationUnit != nil &&
		(scmServiceName(owned) != "" || scheduledTaskName(owned) != "") &&
		(scmServiceName(owned) != scmServiceName(definition) || scheduledTaskName(owned) != scheduledTaskName(definition)) {
		return nil, fmt.Errorf("unit %q still owns a previous native target; stop it before starting the new definition", name)
	}
	triggered := planned != nil && planned.origin != nil && planned.origin.countsStartLimit()
	if triggered || recovery {
		interval, burst := startLimitOf(definition)
		if core.StartLimitHit(rt.startTimes, m.now(), interval, burst) {
			m.failStartLimitLocked(rt)
			if planned != nil {
				planned.completed = true
			}
			return nil, errors.New(core.ReasonStartLimit)
		}
	}
	if recovery {
		// The wait is over, but its context carries this attempt: detach the
		// cancel function, which the worker calls when it returns.
		rt.restartCancel, rt.restartDelay = nil, 0
	} else {
		rt.stopping = false
		rt.cancelRestart()
		if !triggered {
			rt.restartAttempt = 0
			rt.startTimes = nil
		}
	}
	// Every real invocation, including automatic recovery, has a fresh
	// generation. Callbacks from the previous process must become stale.
	rt.operations++
	rt.gen++
	if planned != nil {
		planned.launched, planned.launchGen = true, rt.gen
	}
	// A start can win the operation lock before the exit watcher. Retain the
	// old invocation until cleanup succeeds; a dead main PID is not sufficient.
	evicted := rt.proc
	if evicted != nil {
		rt.setCleanup(cleanupWorkload, true)
	}
	// Starting an active target, trigger or proxy again only renews it. It stays
	// active, so that the restart of a unit bound to it does not miss its peer.
	if rt.state != core.Active || evicted != nil {
		rt.step(core.EventStartRequested)
	}
	if evicted == nil {
		rt.beginAttempt(m.now(), recovery, triggered)
	} // or else once its cleanup has told how it ended
	launchCtx, cancel := context.WithCancel(ctx)
	rt.startCancel = cancel
	return &launchEffect{
		owner: runtimeIdentity{name: name, record: rt, gen: rt.gen}, unit: definition, revision: revision,
		previous: evicted, previousUnit: owned, planned: planned, operation: ctx, ctx: launchCtx,
		recovery: recovery, triggered: triggered,
	}, nil
}

// settleRecoveryLocked ends a due restart that was refused before it could run.
// Its worker is about to return, so the unit must not stay waiting for it.
func (m *Manager) settleRecoveryLocked(rt *unitRuntime, refusal error) {
	if rt.state != core.Activating || rt.sub != core.SubAutoRestart {
		return
	}
	rt.disarmRestart()
	rt.endLoop(m.now())
	if refusal == nil {
		return
	}
	if refusal != core.ErrSkipped {
		rt.step(core.EventMainExited)
	}
	rt.err = refusal.Error()
}

func (m *Manager) releaseLaunch(effect *launchEffect) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := effect.owner.record
	rt.operations--
	rt.launchAbandoned = false
	// The unit gate excludes another launch, so this is still ours. Close may
	// have taken it already.
	if rt.startCancel != nil {
		rt.startCancel()
		rt.startCancel = nil
	}
}

func (m *Manager) applyPreviousCleanup(effect *launchEffect, err error) bool {
	message := waitFailMessage(err)
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := effect.owner.record
	// The watcher of the previous process leaves a newer invocation alone.
	rt.noteExit(m.now())
	rt.settleEnd(m.now())
	rt.beginAttempt(m.now(), effect.recovery, effect.triggered)
	if m.closed || !effect.owner.currentLocked(m) || !rt.sameOp(effect.owner.gen, effect.previous) {
		return false
	}
	if err == nil {
		rt.proc = nil
		rt.setCleanup(cleanupWorkload, false)
	} else {
		rt.err = "previous invocation cleanup: " + message
	}
	return true
}

// repeatable reports whether an automatic restart would run the same definition
// as this attempt, which has not recorded its invocation yet. After a stop the
// unit has none, and a restart would run whatever a reload has brought by then.
func (m *Manager) repeatable(effect *launchEffect) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := effect.owner.record
	return rt.invocationUnit != nil && rt.invocationRevision == effect.revision
}

// recordServiceLaunch reports whether a service or task may be started: only a
// recorded target is stopped by a shutdown or stop that comes later. A process
// is checked again when it is adopted.
func (m *Manager) recordServiceLaunch(effect *launchEffect, native bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := effect.owner.record
	if m.closed || !effect.owner.currentLocked(m) || (native && (rt.stopping || effect.ctx.Err() != nil)) {
		return false
	}
	rt.health, rt.probeFailures = "unknown", 0
	if native {
		rt.invocationUnit = effect.unit
		rt.invocationRevision = effect.revision
		rt.nativeProbeError = ""
		rt.nativeNextProbe = time.Time{}
	}
	interval, burst := startLimitOf(effect.unit)
	rt.startTimes = core.RecordStart(rt.startTimes, m.now(), interval, burst)
	return true
}

func (m *Manager) recordInvocation(effect *launchEffect, invocation, userSID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if effect.owner.currentLocked(m) {
		rt := effect.owner.record
		rt.invocationUnit = effect.unit
		rt.invocationRevision = effect.revision
		rt.invocation = invocation
		rt.removed = false
		rt.history.invocation = invocation
		rt.invocationUserSID = userSID
		rt.invocationLogon, rt.invocationSession, rt.sessionEnded = "", 0, false
		rt.launchingSession, rt.launchLogoffs = false, nil
	}
}

func (m *Manager) recordInvocationUser(effect *launchEffect, userSID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if effect.owner.currentLocked(m) {
		effect.owner.record.invocationUserSID = userSID
	}
}

func (m *Manager) adoptLaunchNotify(effect *launchEffect, notify *notifyRuntime) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || !effect.owner.currentLocked(m) {
		return false
	}
	effect.owner.record.notify = notify
	return true
}

func (m *Manager) retainLaunchFailure(effect *launchEffect, proc runtime.Process, pid int, created time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// The retained record and unit gate exclude removal/replacement. Adopt
	// partial creations even when stop/close has superseded their activation.
	rt := effect.owner.record
	rt.proc = proc
	rt.mainPID = pid
	rt.history.beginRun(pid, created)
	rt.setCleanup(cleanupWorkload, true)
}

// adoptProcess records ownership only. The unit stays activating until
// finishLaunchLocked. false means that the start was overtaken meanwhile.
func (m *Manager) adoptProcess(effect *launchEffect, proc runtime.Process, pid int, created time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := effect.owner.record
	// Retention and the unit gate protect the record. Late creations must be
	// adopted before cleanup so failure remains reachable through Stop.
	rt.proc = proc
	rt.mainPID = pid
	rt.terminated = false
	rt.history.beginRun(pid, created)
	accepted := !m.closed && !rt.stopping && effect.owner.currentLocked(m)
	if accepted && effect.unit.Service.Type == unit.TypeOneshot {
		rt.noteStarted(created) // its start succeeds when it has ended
	}
	return accepted
}

// acceptLaunchCleanup marks the process of a failed start as ending.
func (m *Manager) acceptLaunchCleanup(effect *launchEffect, proc runtime.Process) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rt := effect.owner.record; effect.owner.currentLocked(m) && rt.proc == proc {
		rt.setCleanup(cleanupWorkload, true)
	}
}

type launchDecision struct {
	err      error
	abandon  bool // end the process first, then decide again with that result
	when     time.Time
	recovery *acceptedRecovery
}

// finishLaunchLocked is the one decision about the outcome of a start, for
// every kind of unit and for first starts and restarts alike.
func (m *Manager) finishLaunchLocked(effect *launchEffect, result launchResult) launchDecision {
	rt, name, planned := effect.owner.record, effect.owner.name, effect.planned
	if !effect.owner.currentLocked(m) || (result.process != nil && rt.proc != result.process) {
		return launchDecision{err: errors.Join(errors.New("start superseded"), result.err)}
	}
	// An ended operation publishes nothing: its caller owns the cleanup. The
	// same lock serializes cancellation, which leaves completed members alone.
	canceled := planned != nil && effect.operation.Err() != nil
	overtaken := m.closed || rt.stopping || effect.ctx.Err() != nil
	if result.err == nil && result.process != nil && !result.ended && !canceled {
		switch {
		case overtaken && effect.unit.Service.WaitsForReadiness():
			return launchDecision{abandon: true, err: errors.New("start superseded after readiness")}
		case overtaken:
			return launchDecision{abandon: true, err: errors.New("start superseded before activation")}
		case rt.sessionEnded:
			return launchDecision{abandon: true, err: errors.New(sessionEndReason(rt.invocationSession))}
		}
	}
	if result.process != nil && result.ended {
		rt.proc = nil
		rt.terminated = false
		rt.setCleanup(cleanupWorkload, false)
	} else if result.process != nil && result.err != nil {
		rt.setCleanup(cleanupWorkload, true)
	}
	if canceled {
		if result.process == nil || result.ended {
			rt.noteEnd(m.now(), startFailed, joinDetail("start canceled", result.detail))
			rt.settleEnd(m.now())
		}
		return launchDecision{err: errors.Join(errors.New("start canceled"), result.err)}
	}
	if result.completed && !effect.native() && rt.sessionEnded && !overtaken {
		reason := sessionEndReason(rt.invocationSession)
		result.err, result.detail = errors.Join(errors.New(reason), result.err), joinDetail(reason, result.detail)
		result = result.retryable()
	}
	if result.err == nil {
		if refusal := m.activationRefusalLocked(effect, overtaken); refusal != "" {
			result.err, result.detail = errors.New(refusal), refusal
		}
	}
	if planned != nil {
		planned.completed = true
	}
	svc := effect.unit.Service
	if result.err != nil {
		// Bound units first, while this one still counts as starting: a unit
		// that is bound to them in turn stops with them instead of retrying.
		if !rt.stopping {
			m.queueBoundStopsLocked(name)
		}
		if rt.state != core.Failed {
			rt.step(core.EventStartFailed)
		}
		rt.err = result.detail
		rt.noteEnd(m.now(), startFailed, result.detail)
		defer rt.settleEnd(m.now())
		decision := launchDecision{err: result.err}
		if result.retry && !overtaken && core.ShouldRestart(svc.Restart, result.kind) {
			delay := restartDelay(svc)
			if result.process == nil {
				// Nothing ran, so RestartSec=0 would try again without a pause.
				delay = max(delay, defaultRestartDelay)
			}
			decision.recovery = m.acceptRecoveryLocked(recoveryRequest{owner: effect.owner, delay: delay})
		}
		return decision
	}
	decision := launchDecision{when: m.now()}
	rt.startedSeq = m.daemonLog.Seq()
	if result.completed && effect.native() {
		rt.noteStarted(decision.when)
		rt.note(decision.when, result.detail)
	} else if result.completed {
		rt.noteEnd(decision.when, endVerb(false), "exit status 0")
		defer rt.settleEnd(m.now())
	} else if rt.state != core.Active {
		rt.noteStarted(decision.when)
	}
	if result.completed && !svc.RemainAfterExit {
		m.queueBoundStopsLocked(name)
		rt.publishStartOutcome(core.Inactive)
	} else if rt.state != core.Active {
		rt.step(core.EventStartSucceeded)
	}
	rt.err = ""
	if svc == nil {
		return decision
	}
	rt.lastActive = decision.when // finishLaunch tells the armed timers
	if svc.WaitsForReadiness() {
		rt.health = "ready"
	}
	if effect.native() {
		m.startNativeProbesLocked()
	}
	if result.completed && !effect.native() && core.ShouldRestart(svc.Restart, core.ExitSuccess) {
		decision.recovery = m.acceptRecoveryLocked(recoveryRequest{owner: effect.owner, delay: restartDelay(svc)})
	}
	return decision
}

// activationRefusalLocked returns why an attempt that reported success must
// not be published as one, or nothing.
func (m *Manager) activationRefusalLocked(effect *launchEffect, overtaken bool) string {
	rt := effect.owner.record
	armed := true
	switch effect.unit.Kind {
	case unit.KindTimer:
		armed = rt.timer != nil
	case unit.KindRegistry, unit.KindEventLog, unit.KindPath:
		armed = rt.hub != nil
	}
	switch {
	case overtaken:
		return "start superseded before activation"
	case rt.state == core.Failed && rt.err != "":
		return rt.err // the watch failed right after it was armed
	case rt.cleanupPending():
		return "cleanup remains pending: " + strings.Join(rt.pendingCleanupNames(), ", ")
	case !armed:
		return "trigger was disarmed during its start"
	}
	return ""
}

func (m *Manager) failStartLimitLocked(rt *unitRuntime) {
	if rt == nil {
		return
	}
	rt.cancelRestart()
	switch rt.state {
	case core.Active, core.Activating, core.Inactive:
		_ = rt.step(core.EventMainExited)
	}
	if core.StatusReason(rt.err) != core.ReasonStartLimit {
		// Keep why the last attempt failed next to why there is no next one.
		if rt.err != "" {
			rt.err = core.ReasonStartLimit + ": " + rt.err
		} else {
			rt.err = core.ReasonStartLimit
		}
	}
	if !rt.stopping && rt.unit != nil {
		m.queueBoundStopsLocked(rt.unit.Name)
	}
	m.noteStartLimitLocked(rt)
}
