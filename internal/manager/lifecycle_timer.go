package manager

import (
	"fmt"
	"strings"
	"time"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/timers"
	"github.com/PLN/winunitd/internal/unit"
)

type timerArm struct {
	token    uint64
	revision string
	failure  string // why the last activation failed, until the next success
	failedAt time.Time
}

// Timer admission changes only in these serialized decisions. Engine arm/disarm
// calls update bounded in-memory scheduling state and dispatch no synchronous I/O.
func (m *Manager) acceptTimerArmLocked(u *unit.Unit, revision string) error {
	rt := m.units[u.Name]
	if rt == nil || rt.unavailable || m.closed {
		return fmt.Errorf("timer %q is unavailable or manager is closed", u.Name)
	}
	spec := timerSpec(u)
	spec.ConfigRevision = revision
	if len(spec.OnCalendar) > timers.MaxCalendarExpressions {
		return fmt.Errorf("timer exceeds %d OnCalendar expressions", timers.MaxCalendarExpressions)
	}
	if target := m.units[core.NormalizeName(spec.Unit)]; target != nil {
		spec.UnitActiveAt = target.lastActive
	}
	token := m.engine.Arm(spec)
	if token == 0 {
		return fmt.Errorf("timer arm capacity %d exhausted or scheduler stopped", timers.MaxArmedTimers)
	}
	rt.timer = &timerArm{token: token, revision: revision}
	return nil
}

// noteActivation keeps the outcome of an activation on the arm that asked for
// it. A stop or a new arm in the meantime has no use for it.
func (m *Manager) noteActivation(event timers.Fire, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := m.units[event.Name]
	if rt == nil || rt.timer == nil || rt.timer.token != event.Token {
		return
	}
	if err == nil {
		rt.timer.failure, rt.timer.failedAt = "", time.Time{}
		return
	}
	reason := strings.ReplaceAll(waitFailMessage(err), "\n", "; ")
	rt.timer.failure, rt.timer.failedAt = cutText(reason, maxExitReason), m.now()
	rt.note(rt.timer.failedAt, "activation of "+event.Unit+" failed: "+reason)
}

func (m *Manager) disarmTimer(owner runtimeIdentity) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !owner.currentLocked(m) {
		return
	}
	if m.engine != nil {
		m.engine.Disarm(owner.name)
	}
	owner.record.timer = nil
}

func (m *Manager) disarmAllTimersLocked() {
	if m.engine != nil {
		m.engine.Retain(nil)
	}
	for _, rt := range m.units {
		if rt != nil {
			rt.timer = nil
		}
	}
}

// Reload retains the exact captured arm of active/in-flight timers. Removed or
// unavailable definitions lose admission immediately; re-arm failures are visible.
func (m *Manager) syncTimersLocked() {
	if m.engine == nil {
		return
	}
	keep := make(map[string]bool)
	var toArm []*unit.Unit
	for name, rt := range m.units {
		if rt == nil || rt.unavailable || rt.unit == nil || rt.unit.Kind != unit.KindTimer {
			continue
		}
		armed := rt.timer != nil
		if rt.state != core.Active && !(armed && rt.operations > 0) {
			continue
		}
		keep[name] = true
		if !armed {
			toArm = append(toArm, rt.unit)
		}
	}
	m.engine.Retain(keep)
	for name, rt := range m.units {
		if rt != nil && !keep[name] {
			rt.timer = nil
		}
	}
	for _, u := range toArm {
		rt := m.units[u.Name]
		if err := m.acceptTimerArmLocked(u, rt.configRevision); err != nil {
			rt.publishStartOutcome(core.Failed)
			rt.err = err.Error()
			if !rt.stopping {
				m.queueBoundStopsLocked(u.Name)
			}
		}
	}
}
