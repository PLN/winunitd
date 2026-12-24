package manager

import (
	"fmt"
	"strings"
	"time"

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
	logon   string    // the last logon noted
	looping bool
}

func (rt *unitRuntime) note(text string) {
	name := ""
	if rt.unit != nil {
		name = rt.unit.Name
	}
	rt.diagnostics.RecordNote(name, rt.history.invocation, text)
}

// beginAttempt opens the history of an admitted launch. A timer or watch start
// is neither a restart nor a start by hand.
func (rt *unitRuntime) beginAttempt(now time.Time, recovery, triggered bool) {
	h := &rt.history
	switch {
	case recovery:
		h.restarts++
		h.quick++
		if h.quick > loopRestarts && !h.looping {
			h.looping, h.untold, h.since = true, 0, now
		}
		if h.looping {
			h.untold++
		}
	case !triggered:
		rt.endLoop(now)
		h.restarts = 0
	}
	h.clearRun()
}

func (h *unitHistory) clearRun() {
	h.invocation, h.runStart, h.runEnd, h.runCode, h.runTold = "", time.Time{}, time.Time{}, nil, false
}

// noteStarted records a start that has succeeded, or the creation of a
// oneshot's process, which runs before its start succeeds.
func (rt *unitRuntime) noteStarted(now time.Time) {
	h := &rt.history
	if h.runStart.IsZero() {
		h.startedAt = now
		rt.endLoop(now) // nothing here can crash
	}
	if !h.looping {
		rt.note("started" + rt.startDetail())
	}
}

func (rt *unitRuntime) startDetail() string {
	detail := ""
	if !rt.history.runStart.IsZero() {
		detail = fmt.Sprintf(": pid %d", rt.mainPID)
	}
	if rt.history.restarts != 0 {
		detail += fmt.Sprintf("; restart %d", rt.history.restarts)
	}
	return detail
}

// noteEnd records the end of an attempt: verb says how it ended, reason why.
// The live facts change only when a process is known to have ended. A failed
// start is always a short run, however long it waited for its readiness.
func (rt *unitRuntime) noteEnd(now time.Time, verb, reason string) {
	h := &rt.history
	line, last := verb+": "+reason, "last exit: "+reason
	if verb == startFailed {
		last = "last " + line
	}
	if rt.takeExit(reason) && verb != startFailed && h.runEnd.Sub(h.runStart) >= loopRun {
		rt.endLoop(now)
	}
	h.last = last
	if h.looping {
		h.held = line
		return
	}
	rt.note(line)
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
		rt.note("restart in " + delay.String())
		return
	}
	h.held = "" // the summary counts this one
	if now.Sub(h.since) >= loopInterval {
		rt.summarize(now)
	}
}

// settleEnd writes what a loop held back when no restart follows.
func (rt *unitRuntime) settleEnd(now time.Time) {
	if held := rt.history.held; held != "" {
		rt.history.held = ""
		rt.summarize(now)
		rt.note(held)
	}
}

func (m *Manager) settleHistory(owner runtimeIdentity) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if owner.currentLocked(m) {
		owner.record.settleEnd(m.now())
	}
}

// endLoop returns to a line per event.
func (rt *unitRuntime) endLoop(now time.Time) {
	rt.settleEnd(now)
	rt.summarize(now)
	rt.history.looping, rt.history.quick = false, 0
}

func (rt *unitRuntime) summarize(now time.Time) {
	h := &rt.history
	if h.untold != 0 {
		rt.note(fmt.Sprintf("restarted %s since %s; %s", counted(h.untold, "time"), h.since.Local().Format(historyTime), h.last))
	}
	h.untold, h.since = 0, now
}

// noteStop records a stop that ended something. It runs before the unit gate
// is released, so that a start that follows cannot be in between.
func (m *Manager) noteStop(effect *stopEffect, err error) {
	message := strings.ReplaceAll(waitFailMessage(err), "\n", "; ")
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := effect.owner.record
	if !effect.ended || !effect.owner.currentLocked(m) {
		return
	}
	rt.endLoop(m.now())
	line := "stop failed: " + message
	if err == nil {
		line = stopRequested
		if rt.history.runCode != nil && !rt.history.runTold {
			line += ": " + rt.history.exitText()
		}
	}
	rt.takeExit(joinDetail(stopRequested, message))
	rt.note(line)
}

// sawExit keeps when and how the unit's process ended. The first observation
// counts: the cleanup that follows can take as long as TimeoutStopSec=.
func (m *Manager) sawExit(name string, proc runtime.Process) {
	if proc == nil || proc.Alive() {
		return
	}
	code, known := proc.ExitCode()
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := m.units[name]
	if rt == nil || rt.proc != proc || !rt.history.runEnd.IsZero() {
		return
	}
	rt.history.runEnd = m.now()
	if known {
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
	done := make(chan struct{})
	timer := m.clock().Timer(loopRun)
	go func() {
		defer timer.Stop()
		select {
		case <-done:
			return
		case <-timer.C():
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if rt.proc != proc || !rt.history.looping || !rt.history.runEnd.IsZero() || rt.stopping {
			return
		}
		rt.endLoop(m.now())
		rt.note("running since " + rt.history.runStart.Local().Format(historyTime) + rt.startDetail())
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
