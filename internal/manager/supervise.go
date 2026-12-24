package manager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/journal"
	"github.com/PLN/winunitd/internal/notify"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/unit"
)

const (
	defaultStopTimeout  = 5 * time.Second
	defaultRestartDelay = 100 * time.Millisecond
)

type plannedStart struct {
	origin         activationOrigin
	unit           *unit.Unit
	revision       string
	record         *unitRuntime
	stopEpoch      uint64
	launched       bool   // adapter work was admitted before source invalidation
	completed      bool   // outcome published; a later cancellation leaves the member alone
	gen            uint64 // generation at plan acceptance, for members never launched
	launchGen      uint64 // exact generation captured when this worker acquires an invocation
	joiningOneshot bool   // this plan observed an invocation already waiting for exit
}

// The caller holds the unit gate while observing its current process. Native
// liveness and session work must not hold the lifecycle mutex and delay
// unrelated commands.
func (m *Manager) observeLaunch(name string, planned *plannedStart, recovery bool) launchObservation {
	m.mu.Lock()
	observation := launchObservation{record: m.units[name]}
	var definition *unit.Unit
	if observation.record != nil {
		observation.process = observation.record.proc
		definition = observation.record.launchDefinition(planned, recovery)
	}
	closed := m.closed
	inspect := !closed && observation.record != nil && !observation.record.restartBlocked()
	m.mu.Unlock()
	if inspect && observation.process != nil {
		observation.alive = observation.process.Alive()
		m.sawExit(name, observation.process)
	}
	// Also with a cleanup pending: it can end before admission looks at it.
	if !closed && definition != nil && definition.RequiresInteractiveSession {
		observation.sessionMissing = !m.hasInteractiveSession()
	}
	return observation
}

// launchUnitOwnedOp runs one start under the unit gate, which the caller holds.
// The adapters below only do the work and report what they saw; admission and
// finishLaunchLocked are the only places that change the unit's state.
func (m *Manager) launchUnitOwnedOp(ctx context.Context, name string, planned *plannedStart, recovery *runtimeIdentity) error {
	observation := m.observeLaunch(name, planned, recovery != nil)
	effect, err := m.acceptLaunch(ctx, name, planned, recovery, observation)
	if effect == nil {
		return err
	}
	defer m.releaseLaunch(effect)
	return m.finishLaunch(effect, m.performLaunch(effect))
}

func (m *Manager) performLaunch(effect *launchEffect) launchResult {
	name, u := effect.owner.name, effect.unit
	if evicted := effect.previous; evicted != nil {
		cleanupErr := m.stopProcess(evicted, stopTimeout(effect.previousUnit))
		if cleanupErr == nil && evicted.Alive() {
			cleanupErr = fmt.Errorf("process remains alive after previous invocation cleanup")
		}
		m.sawExit(name, evicted)
		stillOwned := m.applyPreviousCleanup(effect, cleanupErr)
		if cleanupErr != nil {
			return reportLaunch(fmt.Errorf("previous invocation cleanup: %w", cleanupErr))
		}
		if !stillOwned {
			return reportLaunch(fmt.Errorf("start superseded during previous invocation cleanup"))
		}
	}
	switch {
	case u.Kind == unit.KindTimer:
		return reportLaunch(m.armTimer(u, effect.revision))
	case u.Kind == unit.KindRegistry:
		return reportLaunch(m.armRegistry(u, effect.revision))
	case u.Kind == unit.KindEventLog:
		return reportLaunch(m.armEventLog(u, effect.revision))
	case u.Kind == unit.KindPath:
		return reportLaunch(m.armPath(u, effect.revision))
	case u.Kind != unit.KindService || u.Service == nil:
		return launchResult{}
	}
	native := effect.native()
	recorded := m.recordServiceLaunch(effect, native)
	if native {
		if !recorded {
			return reportLaunch(errors.New("start superseded before activation"))
		}
		if u.Service.Type == unit.TypeSCM {
			return m.startSCM(effect.ctx, u)
		}
		return m.startTask(effect.ctx, u)
	}
	if err := m.closeNotify(name); err != nil {
		return reportLaunch(fmt.Errorf("notification cleanup: %w", err))
	}
	m.stopWatchdog(name)

	// Resolve prior output before creating a replacement process. A timed-out
	// stream remains owned; the next attempt waits for it again.
	if err := m.waitJournalContext(effect.ctx, name, stopTimeout(u)); err != nil {
		result := reportLaunch(err)
		if m.repeatable(effect) {
			result = result.retryable()
		}
		return result
	}
	return m.launchProcess(effect)
}

func (m *Manager) launchProcess(effect *launchEffect) launchResult {
	ctx, name, svc := effect.ctx, effect.owner.name, effect.unit.Service
	inv := journal.NewInvocationID()
	// Record the invocation first: recovery after a failed start continues
	// with the invocation's definition, which must be this one.
	m.recordInvocation(effect, inv, "")
	userSID := ""
	if svc.User != "" {
		// Resolve before anything is opened for the invocation: the notify pipe
		// admits this account, and status pairs it with the configured name.
		lookup := m.cfg.LookupAccount
		if lookup == nil {
			lookup = runtime.LookupAccountName
		}
		info, err := lookup(svc.User)
		if err != nil {
			return reportLaunch(&runtime.AccountError{Account: svc.User, Err: err}).retryable()
		}
		userSID = info.SID
		m.recordInvocationUser(effect, userSID)
	}

	env := journal.InjectEnv(unitEnv(svc), inv)
	var nrt *notifyRuntime
	if svc.NeedsNotifyPipe() {
		var err error
		nrt, err = m.openNotify(name, inv, userSID)
		if err != nil {
			return reportLaunch(err, launchFault{"notification cleanup", m.disposeNotify(nrt)}).retryable()
		}
		if !m.adoptLaunchNotify(effect, nrt) {
			return reportLaunch(fmt.Errorf("manager closed during notification open"), launchFault{"notification cleanup", m.disposeNotify(nrt)})
		}
		wd := time.Duration(0)
		if svc.WatchdogMode == unit.WatchdogModeNotify {
			wd = svc.WatchdogSec
		}
		env = notify.Inject(env, nrt.Addr(), wd)
	}

	spec := runtime.StartSpec{
		Unit:         name,
		Type:         svc.Type,
		Argv:         append([]string(nil), svc.ExecStart...),
		Dir:          svc.WorkingDirectory,
		Env:          env,
		TimeoutStart: svc.TimeoutStartSec,
		Limits:       runtime.JobLimitsFromSpec(svc),
		User:         userSID,
		UserSession:  svc.UserSession && userSID != "",
	}
	if svc.Type == unit.TypeNotify {
		// TimeoutStartSec bounds READY=1, not CreateProcess.
		spec.TimeoutStart = 0
	}
	if svc.HasReadinessProbe() {
		var cancel context.CancelFunc
		ctx, cancel = m.clockTimeout(ctx, svc.TimeoutStartSec)
		defer cancel()
		spec.TimeoutStart = 0 // one shared creation/readiness budget above
	}
	launching := m.trackLaunchingJob(&spec, processOwner{unit: name, invocation: inv}, func(pid int, job runtime.Job) {
		if nrt != nil {
			nrt.SetMain(pid, job) // before the process can send anything
		}
	})
	defer m.untrackLaunchingJob(launching)
	if spec.UserSession {
		m.beginSessionLaunch(effect)
	}
	proc, err := m.launch.Start(ctx, spec)
	created := m.now()
	pid := 0
	if proc != nil {
		pid = proc.PID()
	}
	if err != nil {
		if spec.UserSession {
			m.endSessionLaunch(effect)
		}
		if proc != nil {
			// The launcher could not finish cleanup after process creation.
			// This operation retains the record, and the unit lock excludes a
			// replacement. Preserve ownership even if stop/close overtook it.
			m.retainLaunchFailure(effect, proc, pid, created)
			m.sawExit(name, proc)
			m.attachMainCapture(effect, proc, inv)
		}
		result := reportLaunch(err, launchFault{"notification cleanup", m.closeNotify(name)})
		// A setting that Windows refuses is refused every time.
		if core.StatusReason(result.detail) != core.ReasonConfiguration {
			result = result.retryable()
		}
		result.process = proc
		var st *runtime.ExitStatus
		if errors.As(err, &st) {
			result.kind = classifyWait(err)
		}
		return result
	}
	if nrt != nil {
		nrt.SetMain(proc.PID(), proc.Job())
	}
	m.attachMainCapture(effect, proc, inv)
	if !m.adoptProcess(effect, proc, pid, created) {
		if spec.UserSession {
			m.endSessionLaunch(effect)
		}
		return m.abandonLaunch(effect, proc, fmt.Errorf("start superseded during process creation"))
	}
	m.untrackLaunchingJob(launching) // published as rt.proc
	if spec.User != "" {
		m.adoptLaunchLogon(effect, proc, userSID)
	}

	if svc.Type == unit.TypeOneshot {
		return m.waitOneshot(effect, proc)
	}
	if svc.WaitsForReadiness() {
		var err error
		if svc.HasReadinessProbe() {
			err = m.waitProbeReadiness(ctx, effect.owner, proc, svc)
		} else {
			err = m.waitReady(ctx, name, proc, svc.TimeoutStartSec)
		}
		if err != nil {
			err, _ = m.sessionEndCause(effect, proc, err)
			return m.abandonLaunch(effect, proc, err).retryable()
		}
	}
	return launchResult{process: proc}
}

// waitOneshot waits for the exit of a oneshot and releases everything the
// invocation owned, so that its outcome is final when it is published.
func (m *Manager) waitOneshot(effect *launchEffect, proc runtime.Process) launchResult {
	name, u, svc := effect.owner.name, effect.unit, effect.unit.Service
	waitCtx, cancel := m.clockTimeout(effect.ctx, svc.TimeoutStartSec)
	err := proc.Wait(waitCtx)
	m.sawExit(name, proc)
	if err == nil && jobLimitHit(proc) {
		err = errors.New(core.ReasonResourceLimit)
	}
	if effect.ctx.Err() != nil {
		err = fmt.Errorf("start canceled: %w", effect.ctx.Err())
	} else if waitCtx.Err() != nil {
		err = fmt.Errorf("TimeoutStartSec exceeded: %w", waitCtx.Err())
	}
	cancel()
	// A oneshot whose session signed out before it completed failed its
	// start, also when its process exited 0.
	err, signedOut := m.sessionEndCause(effect, proc, err)
	if err != nil {
		result := m.abandonLaunch(effect, proc, err).retryable()
		if !signedOut {
			result.kind = classifyWait(err)
		}
		return result
	}
	// The work is done: a stop that arrives now waits for this bounded
	// teardown, as before, instead of cutting ExecStop= short.
	stopCtx, cancelStop := m.clockTimeout(effect.operation, stopTimeout(u))
	defer cancelStop()
	var helperErr, journalErr, cleanupErr error
	if !svc.RemainAfterExit {
		helperErr = m.cooperativeStop(stopCtx, effect.owner, u, proc, true)
	}
	// Drain the final bytes before Stop closes the process's pipe handles.
	if job := proc.Job(); job != nil {
		cleanupErr = job.Kill()
	}
	if cleanupErr == nil {
		journalErr = m.waitJournalContext(stopCtx, name, stopTimeout(u))
		cleanupErr = m.stopProcessContext(stopCtx, proc, stopTimeout(u))
		if cleanupErr == nil && proc.Alive() {
			cleanupErr = fmt.Errorf("process remains alive after oneshot cleanup")
		}
	}
	notifyErr := m.closeNotifyContext(stopCtx, name, stopTimeout(u))
	result := reportLaunch(nil,
		launchFault{"oneshot cleanup", cleanupErr}, launchFault{"ExecStop", helperErr},
		launchFault{"", journalErr}, launchFault{"notification cleanup", notifyErr})
	result.process, result.ended, result.completed = proc, cleanupErr == nil, true
	return result
}

// abandonLaunch ends the process of a start that failed before activation. The
// failure is published after this, by the same decision as every other outcome.
func (m *Manager) abandonLaunch(effect *launchEffect, proc runtime.Process, cause error) launchResult {
	m.acceptLaunchCleanup(effect, proc)
	m.sawExit(effect.owner.name, proc)
	stopErr := m.stopProcess(proc, stopTimeout(effect.unit))
	m.sawExit(effect.owner.name, proc)
	if stopErr == nil && proc.Alive() {
		stopErr = fmt.Errorf("process remains alive after start cleanup")
	}
	notifyErr := m.closeNotify(effect.owner.name)
	var early *earlyExitError
	if errors.As(cause, &early) {
		if code, exited := proc.ExitCode(); exited {
			cause = fmt.Errorf("%w: %w", cause, &runtime.ExitStatus{Code: code})
		}
	}
	result := reportLaunch(cause, launchFault{"start cleanup", stopErr}, launchFault{"notification cleanup", notifyErr})
	result.process, result.ended = proc, stopErr == nil
	return result
}

// finishLaunch turns the result of an attempt into the unit's outcome and
// starts the workers that outcome needs. The unit gate is still held.
func (m *Manager) finishLaunch(effect *launchEffect, result launchResult) error {
	m.mu.Lock()
	decision := m.finishLaunchLocked(effect, result)
	m.mu.Unlock()
	if decision.abandon {
		result = m.abandonLaunch(effect, result.process, decision.err).retryable()
		m.mu.Lock()
		decision = m.finishLaunchLocked(effect, result)
		m.mu.Unlock()
	}
	name, svc := effect.owner.name, effect.unit.Service
	if decision.err == nil && svc != nil {
		if m.engine != nil {
			m.engine.UnitActive(name, decision.when)
		}
		if result.process != nil && !result.ended {
			if svc.WatchdogEnabled() {
				m.startWatchdog(name, svc, effect.owner.gen)
			}
			go m.watch(name, result.process)
		}
	}
	if decision.recovery != nil {
		go m.runRecovery(decision.recovery)
	}
	return decision.err
}

func (m *Manager) watch(name string, proc runtime.Process) {
	// Wait for the main process or a Job Object MemoryMax=/ProcessLimit=
	// hit; then tear down the unit job so leftover children die. Restart
	// CreateProcess into a new per-unit job.
	cancelLoopEnd := m.watchLoopEnd(name, proc)
	err, limitHit := waitProcOrLimit(proc, func() { m.sawExit(name, proc) })
	cancelLoopEnd()
	unlock := m.ops.lock(name)
	released := false
	release := func() {
		if !released {
			released = true
			unlock()
		}
	}
	defer release()
	effect := m.acceptProcessExitCleanup(name, proc)
	if effect == nil {
		return
	}
	u, wdCancel := effect.unit, effect.cancel
	if wdCancel != nil {
		wdCancel()
	}
	stopCtx, cancelStop := m.clockTimeout(context.Background(), stopTimeout(u))
	defer cancelStop()
	helperErr := m.cooperativeStop(stopCtx, effect.owner, u, proc, effect.stopEligible)
	cleanupErr := m.stopProcessContext(stopCtx, proc, stopTimeout(u))
	m.sawExit(name, proc)
	if cleanupErr == nil && proc.Alive() {
		cleanupErr = fmt.Errorf("process remains alive after exit cleanup")
	}
	notifyErr := m.closeNotifyContext(stopCtx, name, stopTimeout(u))
	cancelStop() // the budget is for the cleanup, not for the restart wait below
	exit := processExitCompletion{
		owner: effect.owner, process: proc, cleanupErr: cleanupErr, waitErr: err, helperErr: helperErr, limitHit: limitHit,
		faults: faultDetail(launchFault{"ExecStop", helperErr}, launchFault{"exit cleanup", cleanupErr}, launchFault{"notification cleanup", notifyErr}),
	}
	if u != nil {
		exit.service = u.Service
	}
	// The outcome and a restart are decided while the gate is still held, so no
	// other operation can see the unit between its exit and that decision.
	work := m.applyProcessExit(exit)
	release()
	if work != nil {
		m.runRecovery(work)
	}
}

// waitProcOrLimit also reports whether the exit is that of a limit, which Windows
// can tell a moment later. exited is called at once when the process has ended.
func waitProcOrLimit(proc runtime.Process, exited func()) (error, bool) {
	if proc == nil {
		return nil, false
	}
	errCh := make(chan error, 1)
	go func() {
		err := proc.Wait(context.Background())
		exited()
		errCh <- err
	}()
	var limitC <-chan struct{}
	if job := proc.Job(); job != nil {
		limitC = job.ResourceLimitC()
	}
	if limitC == nil {
		err := <-errCh
		return err, jobLimitHit(proc)
	}
	select {
	case err := <-errCh:
		if jobLimitHit(proc) {
			return err, true
		}
		select {
		case <-limitC:
			return err, true
		case <-time.After(150 * time.Millisecond):
			return err, jobLimitHit(proc)
		}
	case <-limitC:
		if job := proc.Job(); job != nil {
			_ = job.Kill()
		}
		select {
		case err := <-errCh:
			return err, true
		case <-time.After(2 * time.Second):
			return fmt.Errorf("resource-limit"), true
		}
	}
}

func jobLimitHit(proc runtime.Process) bool {
	if proc == nil {
		return false
	}
	job := proc.Job()
	return job != nil && job.ResourceLimitHit()
}

// runRecovery waits out an accepted delay and relaunches through the unit gate.
// Whoever cancels the wait has already settled the unit; every other way out
// goes through launch admission, which settles it.
func (m *Manager) runRecovery(work *acceptedRecovery) {
	defer work.cancel()
	name, owner := work.owner.name, work.owner
	if work.delay > 0 {
		timer := m.clock().Timer(work.delay)
		select {
		case <-work.Done():
			timer.Stop()
			return
		case <-timer.C():
		}
	}
	unlock, err := m.ops.lockContext(work, name)
	if err != nil {
		return
	}
	defer unlock()
	// Stop, recreation, or another start can win while this worker waits for
	// the unit gate. Admission validates the same owner again.
	_ = m.launchUnitOwnedOp(work, name, nil, &owner)
}

func classifyWait(err error) core.ExitKind {
	if err == nil {
		return core.ExitSuccess
	}
	var st *runtime.ExitStatus
	if errors.As(err, &st) {
		if st.SignalEquivalent() {
			return core.ExitAbnormal
		}
		if st.Failed() {
			return core.ExitFailure
		}
		return core.ExitSuccess
	}
	return core.ExitAbnormal
}

func waitFailMessage(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func restartDelay(svc *unit.ServiceSpec) time.Duration {
	if svc != nil && svc.RestartSecSet {
		return svc.RestartSec
	}
	return defaultRestartDelay
}

func stopTimeout(u *unit.Unit) time.Duration {
	if u != nil && u.Service != nil && u.Service.TimeoutStopSecSet {
		return u.Service.TimeoutStopSec
	}
	return defaultStopTimeout
}

func (m *Manager) stopProcess(proc runtime.Process, timeout time.Duration) error {
	return m.stopProcessContext(context.Background(), proc, timeout)
}

func (m *Manager) stopProcessContext(ctx context.Context, proc runtime.Process, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if proc == nil {
		return nil
	}
	// Stop divides its limit between ending the job, the last output and closing.
	// ExecStop may have used a part of it.
	limit := timeout
	if timeout > 0 {
		limit = max(time.Millisecond, m.remainingStopBudget(ctx, timeout))
	}
	return m.awaitStop(ctx, stopKey{proc: proc}, timeout, func() error { return proc.Stop(limit) })
}

func (m *Manager) awaitStop(ctx context.Context, key stopKey, timeout time.Duration, stop func() error) error {
	return m.stops.wait(ctx, m.clock(), key, timeout, stop)
}

// unitEnv is what a unit's processes start with before the manager's own
// variables: the manager's environment with Environment= applied, or for a
// User= unit only Environment=, which the launcher applies over the
// account's environment.
func unitEnv(svc *unit.ServiceSpec) []string {
	if svc.User == "" {
		return mergeEnv(svc.Environment)
	}
	out := make([]string, 0, len(svc.Environment))
	for _, v := range svc.Environment {
		out = append(out, v.Name+"="+v.Value)
	}
	return out
}

func mergeEnv(extra []unit.EnvVar) []string {
	base := os.Environ()
	if len(extra) == 0 {
		return base
	}
	index := make(map[string]int, len(base))
	for i, e := range base {
		name, _, _ := strings.Cut(e, "=")
		index[envKey(name)] = i
	}
	for _, v := range extra {
		kv := v.Name + "=" + v.Value
		if i, ok := index[envKey(v.Name)]; ok {
			base[i] = kv
			continue
		}
		index[envKey(v.Name)] = len(base)
		base = append(base, kv)
	}
	return base
}

func envKey(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) {
			return unicode.ToUpper(r)
		}
		return r
	}, name)
}

func (m *Manager) hasInteractiveSession() bool {
	if m.cfg.HasInteractiveSession == nil {
		return true
	}
	return m.cfg.HasInteractiveSession()
}

// journalOrigin is user-manager identity for v=2 journal lines.
// System-scope leaves session and user SID empty.
func (m *Manager) journalOrigin() journal.Origin {
	if m == nil || !m.cfg.UserScope {
		return journal.Origin{}
	}
	o := journal.Origin{UserSID: m.cfg.NotifySID}
	if m.cfg.SessionID != nil {
		o.Session = m.cfg.SessionID()
	} else if o.UserSID != "" {
		o.Session = runtime.SIDSession(o.UserSID)
	}
	return o
}
