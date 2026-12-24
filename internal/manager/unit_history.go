package manager

import (
	"fmt"
	"strings"
	"time"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
)

// A unit's journal gets a line in the stream daemon for every start, end,
// restart and stop. Status shows the last of them. A unit that keeps failing
// gets a summary instead, so that it does not push out its own output.
const (
	loopRestarts  = 5                // automatic restarts in a row that still get their own lines
	loopRun       = time.Minute      // a run this long ends the loop
	loopInterval  = 10 * time.Minute // between two summaries
	maxExitReason = 1024
	startFailed   = "start failed"
	notEnded      = "could not be ended"
	stopRequested = "stopped by request"
	historyTime   = "2006-01-02 15:04:05"
)

// unitHistory belongs to a unitRuntime and is guarded by the manager mutex.
type unitHistory struct {
	// What status shows. An exit stays until the next one.
	startedAt      time.Time
	restarts       uint64 // since the last start that was not automatic
	lastExitAt     time.Time
	lastExitCode   *uint32
	lastExitReason string

	// The current attempt. The invocation is empty until the attempt has one,
	// and runStart is zero until it has a process.
	recovery   bool // an automatic restart
	invocation string
	runStart   time.Time
	runEnd     time.Time // when the process was first seen to have ended
	runCode    *uint32
	runTold    bool // its end is recorded; what remains is cleanup

	// The restart loop.
	quick   int       // automatic restarts since the last long run or start by hand
	untold  int       // restarts without a line since the time below
	since   time.Time // when the lines, or the last summary, stopped
	last    string    // the last end, for the summary
	held    string    // the line of an end that is not known to restart yet
	heldAt  time.Time
	logon   string // the last logon noted
	looping bool
}

// note writes a line with the time of what it tells, which can be earlier than
// the decision that writes it.
func (rt *unitRuntime) note(at time.Time, text string) {
	name := ""
	if rt.unit != nil {
		name = rt.unit.Name
	}
	rt.diagnostics.RecordNote(at, name, rt.history.invocation, text)
}

// beginAttempt opens the history of an admitted launch. A timer or watch start
// is neither a restart nor a start by hand: it ends the loop, but not the count.
func (rt *unitRuntime) beginAttempt(now time.Time, recovery, triggered bool) {
	h := &rt.history
	if recovery {
		h.restarts++
		h.quick++
		if h.quick > loopRestarts && !h.looping {
			h.looping, h.untold, h.since = true, 0, now
		}
		if h.looping {
			h.untold++
		}
	} else {
		rt.endLoop(now)
		if !triggered {
			h.restarts = 0
		}
	}
	h.recovery, h.invocation = recovery, ""
	h.runStart, h.runEnd, h.runCode, h.runTold = time.Time{}, time.Time{}, nil, false
}

// beginRun records the creation of the attempt's process. A failed launch can
// leave handles without a process, which neither starts nor ends.
func (h *unitHistory) beginRun(pid int, created time.Time) {
	if pid > 0 {
		h.runStart, h.startedAt = created, created
	}
}

// noteStarted records a start that has succeeded, or the creation of a
// oneshot's process, which runs before its start succeeds.
func (rt *unitRuntime) noteStarted(now time.Time) {
	h := &rt.history
	at := h.runStart
	if at.IsZero() {
		at, h.startedAt = now, now
		rt.endLoop(now) // nothing here can crash
	}
	if !h.looping {
		rt.note(at, "started"+rt.startDetail())
	}
}

func (rt *unitRuntime) startDetail() string {
	detail := ""
	if !rt.history.runStart.IsZero() {
		detail = fmt.Sprintf(": pid %d", rt.mainPID)
	}
	if rt.history.recovery {
		detail += fmt.Sprintf("; restart %d", rt.history.restarts)
	}
	return detail
}

// noteEnd records the end of an attempt: verb says how it ended, reason why.
// The live facts change only when a process is known to have ended. A failed
// start is always a short run, however long it waited for its readiness.
func (rt *unitRuntime) noteEnd(now time.Time, verb, reason string) {
	h := &rt.history
	at := now
	exited := rt.takeExit(reason)
	if verb != startFailed {
		switch {
		case exited:
			at = h.runEnd
			if h.runEnd.Sub(h.runStart) >= loopRun {
				rt.endLoop(now)
			}
		case !h.runStart.IsZero() && h.runEnd.IsZero():
			verb = notEnded // its watcher notes the exit when it comes
		}
	}
	line := verb + ": " + reason
	switch verb {
	case startFailed:
		h.last = "last " + line
	case notEnded:
		h.last = line
	default:
		h.last = "last exit: " + reason
	}
	if h.looping {
		h.held, h.heldAt = line, at
		return
	}
	rt.note(at, line)
}

// noteExit records an observed exit that no other line has told.
func (rt *unitRuntime) noteExit(now time.Time) {
	if h := &rt.history; !h.runEnd.IsZero() && !h.runTold {
		rt.noteEnd(now, endVerb(false), h.exitText())
	}
}

// takeExit moves an observed exit to the live facts, once.
func (rt *unitRuntime) takeExit(reason string) bool {
	h := &rt.history
	if h.runEnd.IsZero() || h.runTold {
		return false
	}
	h.runTold = true
	h.lastExitAt, h.lastExitCode, h.lastExitReason = h.runEnd, h.runCode, cutText(reason, maxExitReason)
	return true
}

func (h *unitHistory) exitText() string {
	if h.runCode == nil {
		return "exit status unknown"
	}
	return (&runtime.ExitStatus{Code: *h.runCode}).Error()
}

// noteRestart records an accepted automatic restart.
func (rt *unitRuntime) noteRestart(now time.Time, delay time.Duration) {
	h := &rt.history
	if !h.looping {
		rt.note(now, "restart in "+delay.String())
		return
	}
	h.held = "" // the summary counts this one
	if now.Sub(h.since) >= loopInterval {
		rt.summarize(now)
	}
}

// settleEnd ends a loop whose last end has no restart after it. A restart that
// waits for a stop helper can still come: releaseStopHelper decides then.
func (rt *unitRuntime) settleEnd(now time.Time) {
	if rt.history.held != "" && rt.refusedRestart == nil {
		rt.endLoop(now)
	}
}

func (m *Manager) settleHistory(owner runtimeIdentity) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if owner.currentLocked(m) {
		owner.record.settleEnd(m.now())
	}
}

// endLoop writes what the loop held back and returns to a line per event.
func (rt *unitRuntime) endLoop(now time.Time) {
	h := &rt.history
	rt.summarize(now)
	if h.held != "" {
		rt.note(h.heldAt, h.held)
	}
	h.held, h.looping, h.quick = "", false, 0
}

func (rt *unitRuntime) summarize(now time.Time) {
	h := &rt.history
	if h.untold != 0 {
		rt.note(now, fmt.Sprintf("restarted %s since %s; %s", counted(h.untold, "time"), h.since.Local().Format(historyTime), h.last))
	}
	h.untold, h.since = 0, now
}

// noteStop records a stop that failed or ended something, but not the successful
// retry of a cleanup after the end was told. It runs before the unit gate is
// released, so that a start that follows cannot be in between.
func (m *Manager) noteStop(effect *stopEffect, err error) {
	message := strings.ReplaceAll(waitFailMessage(err), "\n", "; ")
	m.mu.Lock()
	defer m.mu.Unlock()
	rt, now := effect.owner.record, m.now()
	h := &rt.history
	untold := effect.process != nil && !h.runStart.IsZero() && !h.runTold
	if !effect.owner.currentLocked(m) || (err == nil && !effect.stopEligible && !untold) {
		return
	}
	rt.endLoop(now)
	exited := rt.takeExit(joinDetail(stopRequested, message))
	switch {
	case err != nil:
		rt.note(now, "stop failed: "+message)
	case exited && h.runCode != nil:
		rt.note(h.runEnd, stopRequested+": "+h.exitText())
	case exited:
		rt.note(h.runEnd, stopRequested)
	default:
		rt.note(now, stopRequested)
	}
}

// sawExit keeps when and how the unit's process ended. The time is that of the
// first observation: the cleanup that follows can take as long as
// TimeoutStopSec=. Windows can tell the code later than the end.
func (m *Manager) sawExit(name string, proc runtime.Process) {
	if proc == nil || proc.Alive() {
		return
	}
	code, known := proc.ExitCode()
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := m.units[name]
	if rt == nil || rt.proc != proc || rt.history.runStart.IsZero() {
		return
	}
	if rt.history.runEnd.IsZero() {
		rt.history.runEnd = m.now()
	}
	if known && rt.history.runCode == nil {
		rt.history.runCode = &code
	}
}

// watchLoopEnd ends a restart loop once a run has lasted long enough. The exit
// that would end it may never come. The caller cancels it when the process ends.
func (m *Manager) watchLoopEnd(name string, proc runtime.Process) (cancel func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := m.units[name]
	if rt == nil || rt.proc != proc || !rt.history.looping {
		return func() {}
	}
	endLocked := func() {
		h := &rt.history
		if m.closed || rt.proc != proc || rt.state != core.Active || rt.terminated || rt.stopping ||
			!h.looping || !h.runEnd.IsZero() {
			return // it is ending already
		}
		now := m.now()
		rt.endLoop(now)
		rt.note(now, "running since "+h.runStart.Local().Format(historyTime)+rt.startDetail())
	}
	// Part of the minute can have passed before the unit was ready.
	left := loopRun - m.now().Sub(rt.history.runStart)
	if left <= 0 {
		endLocked()
		return func() {}
	}
	done := make(chan struct{})
	timer := m.clock().Timer(left)
	go func() {
		defer timer.Stop()
		select {
		case <-done:
			return
		case <-timer.C():
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		endLocked()
	}()
	return func() { close(done) }
}

func (h *unitHistory) status(st *protocol.UnitStatus) {
	stamp := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format(time.RFC3339Nano)
	}
	st.StartedAt, st.Restarts = stamp(h.startedAt), h.restarts
	st.LastExitAt, st.LastExitReason = stamp(h.lastExitAt), h.lastExitReason
	if h.lastExitCode != nil {
		code := *h.lastExitCode
		st.LastExitCode = &code
	}
}

// endVerb tells an end that the manager or Windows enforced from an exit.
func endVerb(forced bool) string {
	if forced {
		return "ended"
	}
	return "exited"
}
