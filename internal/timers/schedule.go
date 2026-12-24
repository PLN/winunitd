package timers

import "time"

// Spec is one timer unit's schedule (DESIGN.md §17, §74).
type Spec struct {
	ConfigRevision string // opaque identity supplied by the configuration owner

	Name string
	Unit string // activated unit; empty means same basename .service

	OnBootSec       time.Duration
	OnStartupSec    time.Duration
	OnUnitActiveSec time.Duration
	OnCalendar      []Calendar
	Persistent      bool

	OnBootSecSet       bool
	OnStartupSecSet    bool
	OnUnitActiveSecSet bool

	// UnitActiveAt is the last successful start of Unit that the caller knows,
	// for a timer that is armed after it. Zero means none.
	UnitActiveAt time.Time
}

// Runtime is per-activation and persistent timer state (DESIGN.md §17).
type Runtime struct {
	Activation     Activation
	LastScheduled  time.Time
	LastActual     time.Time
	LastSuccess    time.Time
	LastUnitActive time.Time
	ArmedAt        time.Time // first arm of a persistent calendar timer, until its first run
	Boot           BootRecord
	FiredBoot      bool
	FiredStartup   bool
}

// BootRecord is what the last successful activation leaves for a manager that
// starts again in the same Windows boot. It says nothing about another boot or
// another target.
type BootRecord struct {
	ID        uint32    `json:"id"`
	Unit      string    `json:"unit"`
	Delivered bool      `json:"delivered,omitempty"` // OnBootSec has had its run
	Active    time.Time `json:"active,omitzero"`     // last start of Unit, for OnUnitActiveSec
}

// Activation is a persistent calendar delivery attempt. A recovered pending
// record retains its ID; success/failure describes activation, not workload exit.
type Activation struct {
	ID        string    `json:"id"`
	Unit      string    `json:"unit"`
	Result    string    `json:"result"`
	Scheduled time.Time `json:"scheduled"`
	Actual    time.Time `json:"actual"`
}

// NextDeadline is the earliest due time for spec given rt and clk.
// ok is false when nothing is scheduled (for example only OnUnitActiveSec
// and the activated unit has never been active).
func NextDeadline(spec Spec, rt Runtime, clk Clock) (time.Time, bool) {
	next, _, ok := nextDeadline(spec, rt, clk)
	return next, ok
}

// Keep the wall deadline separate from the projected relative deadline. A
// clock change can cross the latter without advancing its monotonic source.
func nextDeadline(spec Spec, rt Runtime, clk Clock) (next, wall time.Time, ok bool) {
	now := clk.now()
	var earliest time.Time
	found := false
	consider := func(t time.Time, wallBased bool) {
		if t.IsZero() {
			return
		}
		if t.Before(now) {
			t = now
		}
		if !found || t.Before(earliest) {
			earliest = t
			found = true
		}
		if wallBased && (wall.IsZero() || t.Before(wall)) {
			wall = t
		}
	}

	if spec.OnBootSecSet && !rt.FiredBoot {
		consider(bootDue(spec, clk, now), false)
	}
	if spec.OnStartupSecSet && !rt.FiredStartup {
		consider(startupDue(spec, clk, now), false)
	}
	if spec.OnUnitActiveSecSet && !rt.LastUnitActive.IsZero() {
		due := rt.LastUnitActive.Add(spec.OnUnitActiveSec)
		// consume() reschedules before UnitActive updates LastUnitActive.
		// The due just fired is then <= LastActual; clamping it to now would
		// re-fire the same due until launchUnit bumps last-active.
		if rt.LastActual.IsZero() || due.After(rt.LastActual) {
			consider(due, true)
		}
	}
	// A run covers every calendar time up to it, also after the clock was set
	// back. Further ahead than a day, the date of that run itself was wrong.
	from := now
	if last := lastRun(rt); last.After(now) && !last.After(now.Add(maxClockRollback)) {
		from = last.In(now.Location()) // stored times are in UTC
	}
	for _, cal := range spec.OnCalendar {
		if spec.Persistent {
			if catchup, ok := persistentCatchup(cal, rt, now); ok {
				consider(catchup, true)
				continue
			}
		}
		consider(cal.Next(from), true)
	}
	return earliest, wall, found
}

func bootDue(spec Spec, clk Clock, now time.Time) time.Time {
	elapsed := clk.sinceBoot()
	if elapsed >= spec.OnBootSec {
		return now
	}
	return now.Add(spec.OnBootSec - elapsed)
}

func startupDue(spec Spec, clk Clock, now time.Time) time.Time {
	elapsed := clk.sinceStart()
	if elapsed >= spec.OnStartupSec {
		return now
	}
	return now.Add(spec.OnStartupSec - elapsed)
}

const maxClockRollback = 24 * time.Hour

// lastRun is the later of when the last run was due and when it came. A retry
// after the clock was set back can come before its due time. Round drops the
// monotonic reading, with which a comparison would not see that the clock was
// set back.
func lastRun(rt Runtime) time.Time {
	scheduled, actual := rt.LastScheduled.Round(0), rt.LastActual.Round(0)
	if scheduled.After(actual) {
		return scheduled
	}
	return actual
}

func persistentCatchup(cal Calendar, rt Runtime, now time.Time) (time.Time, bool) {
	since := lastRun(rt)
	if since.IsZero() {
		since = rt.ArmedAt
	}
	if since.IsZero() {
		return time.Time{}, false
	}
	prev := cal.Previous(now)
	if prev.IsZero() || !prev.After(since) {
		return time.Time{}, false
	}
	return now, true
}

// MarkFired records that a deadline was consumed so one-shot relative
// triggers (OnBootSec / OnStartupSec) do not repeat for this activation.
func MarkFired(spec Spec, rt *Runtime, clk Clock, scheduled, actual time.Time) {
	if rt == nil {
		return
	}
	rt.LastScheduled = scheduled
	consumeRun(spec, rt, clk, actual)
}

// consumeRun records a run, new or retried, with the relative delays that have
// passed by then: one run serves them all.
func consumeRun(spec Spec, rt *Runtime, clk Clock, actual time.Time) {
	rt.LastActual = actual
	if spec.OnBootSecSet && !rt.FiredBoot {
		due := bootDue(spec, clk, actual)
		if !due.After(actual) {
			rt.FiredBoot = true
		}
	}
	if spec.OnStartupSecSet && !rt.FiredStartup {
		due := startupDue(spec, clk, actual)
		if !due.After(actual) {
			rt.FiredStartup = true
		}
	}
}
