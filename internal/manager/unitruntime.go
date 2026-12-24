package manager

import (
	"context"
	"errors"
	"time"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/journal"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/unit"
)

// unitRuntime is all per-unit manager state. Removing a name from
// Manager.units tears this down in one place (issue #26).
type unitRuntime struct {
	diagnostics        *journal.Store
	capture            *journal.Capture
	unit               *unit.Unit
	invocationUnit     *unit.Unit // captured service definition; reload only replaces unit
	configRevision     string
	invocationRevision string // last service invocation's captured acceptance identity
	lastOperationID    string
	enabled            bool
	targets            []string
	unavailable        bool // latest reload has no valid configuration for this record
	removed            bool // a reload during this invocation had none
	operations         int  // in-flight lifecycle calls retain the record across reload

	state             core.State
	sub               core.Substate
	gen               uint64
	stopEpoch         uint64          // invalidates starts admitted before a stop request
	proc              runtime.Process // whoever clears this owns job.Kill+Close (#25)
	mainPID           int             // captured on process adoption; no status-time kernel query
	notify            *notifyRuntime
	watchdog          context.CancelFunc
	startCancel       context.CancelFunc
	restartCancel     context.CancelFunc
	restartAttempt    uint32 // saturating exponent step since the last explicit launch
	restartDelay      time.Duration
	restartGeneration uint64
	refusedRestart    *refusedRestart
	launchAbandoned   bool // shutdown went on without this start, which is still inside the OS
	stopping          bool
	terminated        bool
	cleanup           cleanupResources
	stopHelper        *stopHelperWork
	stopHelperAttempt string
	invocation        string
	invocationUserSID string // the User= account the invocation resolved
	// The logon of the invocation's process (UserLogon=): runtime.LogonS4U or
	// runtime.LogonSession, and the session whose token it copied.
	invocationLogon   string
	invocationSession uint32
	sessionEnded      bool     // that session signed out; the invocation is ending
	launchingSession  bool     // a session-or-s4u launch is inside Launcher.Start
	launchLogoffs     []uint32 // sign-outs delivered while launchingSession
	hub               *watchRuntime
	timer             *timerArm
	err               string
	startTimes        []time.Time
	nativeNextProbe   time.Time
	nativeProbeError  string
	health            string
	probeFailures     int
	history           unitHistory
	startedSeq        uint64    // the last daemon-log record before the last successful start
	lastActive        time.Time // last successful start of a service, for a timer armed after it
}

// ownedUnit selects the definition that controls an existing invocation. Unit
// definitions are immutable after loading. Callers hold the manager mutex.
func (rt *unitRuntime) ownedUnit() *unit.Unit {
	if rt.invocationUnit != nil {
		return rt.invocationUnit
	}
	return rt.unit
}

// step applies a lifecycle event. Illegal transitions are logged and
// not applied (issue #35): the live proc is not rewritten as Active or
// Failed just because an event arrived from the wrong from-state.
func (rt *unitRuntime) step(ev core.Event) bool {
	if rt == nil {
		return false
	}
	st, sub, err := core.Step(rt.state, rt.sub, ev)
	if err != nil {
		name := ""
		if rt.unit != nil {
			name = rt.unit.Name
		}
		rt.diagnostics.RecordDiagnostic(name, rt.invocation, err.Error()+" (not applied)")
		return false
	}
	rt.state = st
	rt.sub = sub
	return true
}

// publishStartOutcome publishes an identity-checked explicit member result.
// Unlike step, it also covers target/watch/native starts and never-launched
// rejections which have no process start-requested event. Its callers enforce
// stop precedence and cannot replay a transaction snapshot. Keep the state and
// substate pair coherent; preserve the cause of an already failed watchdog.
func (rt *unitRuntime) publishStartOutcome(state core.State) {
	switch state {
	case core.Active:
		rt.state, rt.sub = core.Active, core.SubRunning
	case core.Inactive:
		rt.state, rt.sub = core.Inactive, core.SubNone
	case core.Failed:
		if rt.state != core.Failed || rt.sub != core.SubWatchdog {
			rt.sub = core.SubNone
		}
		rt.state = core.Failed
	}
}

// sameOp reports whether this runtime still owns the lifecycle op that
// captured gen. If a different proc is now installed, the captured op
// must not apply a terminal state (issue #24; same idea as watch()).
func (rt *unitRuntime) sameOp(gen uint64, proc runtime.Process) bool {
	if rt == nil || rt.gen != gen {
		return false
	}
	if rt.proc != nil && rt.proc != proc {
		return false
	}
	return true
}

// refusedRestart is an automatic restart that only the unfinished stop helper
// of the ended invocation refused. Releasing that helper reserves it once;
// whatever cancels a restart forgets it.
type refusedRestart struct {
	helper  *stopHelperWork
	request recoveryRequest
}

// rememberRestart keeps a restart that Restart= wants for an invocation whose
// own process is gone, when its stop helper is what still blocks it. After its
// file was removed there is none, also when a unit of that name has returned.
func (rt *unitRuntime) rememberRestart(request recoveryRequest) {
	if rt.stopHelper != nil && rt.proc == nil && !rt.stopping && !rt.removed {
		rt.refusedRestart = &refusedRestart{helper: rt.stopHelper, request: request}
	}
}

func (rt *unitRuntime) cancelRestart() {
	if rt != nil {
		rt.restartDelay = 0
		rt.refusedRestart = nil
	}
	if rt == nil || rt.restartCancel == nil {
		return
	}
	c := rt.restartCancel
	rt.restartCancel = nil
	c()
}

// disarmRestart cancels a pending restart and takes the unit out of the wait
// that it owned. Nothing would end that state once its worker is gone.
func (rt *unitRuntime) disarmRestart() {
	rt.cancelRestart()
	if rt.state == core.Activating && rt.sub == core.SubAutoRestart {
		rt.step(core.EventRestartCancelled)
	}
}

// unitTeardown holds async control handles taken off a unitRuntime so
// dropping or closing the unit cannot relaunch or leave a stale substate.
type unitTeardown struct {
	start    context.CancelFunc
	watchdog context.CancelFunc
	notify   *notifyRuntime
	restart  context.CancelFunc
	hub      *watchRuntime
}

// detachAsync takes watchdog, notify, restart timer, and hub watches.
// It does not Stop the process (DESIGN.md §33: vanished units are not stopped).
func (rt *unitRuntime) detachAsync() unitTeardown {
	if rt == nil {
		return unitTeardown{}
	}
	rt.restartDelay = 0
	rt.refusedRestart = nil
	td := unitTeardown{
		start:    rt.startCancel,
		watchdog: rt.watchdog,
		notify:   rt.notify,
		restart:  rt.restartCancel,
		hub:      rt.hub,
	}
	rt.watchdog = nil
	rt.startCancel = nil
	rt.notify = nil
	rt.restartCancel = nil
	rt.hub = nil
	return td
}

func (td unitTeardown) cancelNonblocking() {
	if td.start != nil {
		td.start()
	}
	if td.restart != nil {
		td.restart()
	}
	if td.watchdog != nil {
		td.watchdog()
	}
	if td.hub != nil && td.hub.cancel != nil {
		td.hub.cancel()
	}
}

func (td unitTeardown) closeBlocking() error {
	var result error
	if td.notify != nil {
		result = td.notify.Close()
	}
	if td.hub != nil {
		result = errors.Join(result, td.hub.stop())
	}
	return result
}

func (m *Manager) runtimeLocked(name string) *unitRuntime {
	if m == nil || m.units == nil {
		return nil
	}
	return m.units[name]
}

func (m *Manager) procOfLocked(name string) runtime.Process {
	if rt := m.runtimeLocked(name); rt != nil {
		return rt.proc
	}
	return nil
}

func (m *Manager) errOfLocked(name string) string {
	if rt := m.runtimeLocked(name); rt != nil {
		return rt.err
	}
	return ""
}

func (m *Manager) stoppingOfLocked(name string) bool {
	if rt := m.runtimeLocked(name); rt != nil {
		return rt.stopping
	}
	return false
}
