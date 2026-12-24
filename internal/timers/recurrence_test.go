package timers

import (
	"sync/atomic"
	"testing"
	"time"
)

// recordingEngine reports every run as successful and as a start of its unit.
func recordingEngine(t *testing.T, clk Clock, store *Store) (*Engine, *atomic.Int32) {
	t.Helper()
	clk.Changed = nil // the test calls ClockChanged itself
	var runs atomic.Int32
	var e *Engine
	e = NewEngine(clk, store, func(event Fire) {
		runs.Add(1)
		e.UnitActive(event.Unit, clk.Now())
		e.RecordResult(event, true)
	})
	t.Cleanup(e.Stop)
	return e, &runs
}

func wantRuns(t *testing.T, e *Engine, runs *atomic.Int32, want int32) {
	t.Helper()
	e.fires.Wait()
	if got := runs.Load(); got != want {
		t.Fatalf("runs = %d, want %d; status %+v", got, want, e.Status("work.timer"))
	}
}

// The machine was off at the first time of a new persistent timer.
func TestPersistentTimerCatchesUpItsFirstTime(t *testing.T) {
	store, spec, now := intentFixture(t) // daily, armed at noon
	first, _ := recordingEngine(t, NewFake(now).Clock(), store)
	first.Arm(spec)
	waitNext(t, first, spec.Name, now.Add(12*time.Hour))
	if s := first.Status(spec.Name); !s.Last.IsZero() {
		t.Fatalf("status shows a run that never was: %+v", s)
	}
	first.Stop()

	later := now.Add(21 * time.Hour)
	second, runs := recordingEngine(t, NewFake(later).Clock(), store)
	second.Arm(spec)
	waitNext(t, second, spec.Name, now.Add(36*time.Hour))
	wantRuns(t, second, runs, 1)
}

func TestCalendarAfterClockSetBack(t *testing.T) {
	loc := mustLoc(t, "Europe/Amsterdam")
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 12, day, hour, minute, 0, 0, loc) }
	for _, tc := range []struct {
		name         string
		resume, back time.Time
		next         time.Time
	}{
		{"a minute", at(23, 13, 0), at(23, 12, 59), at(23, 14, 0)},
		// The one run after sleep was due at 13:00 and covers 14:00 as well.
		{"over a coalesced time", at(23, 14, 1), at(23, 13, 59), at(24, 13, 0)},
		{"two days", at(23, 13, 0), at(21, 12, 59), at(21, 13, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, spec, _ := intentFixture(t)
			spec.OnCalendar = []Calendar{mustCal(t, "*-*-* 13:00"), mustCal(t, "*-*-* 14:00")}
			f := NewFake(at(23, 12, 0))
			e, runs := recordingEngine(t, f.Clock(), store)
			e.Arm(spec)
			waitNext(t, e, spec.Name, at(23, 13, 0))
			f.Suspend(tc.resume.Sub(f.Now()))
			e.ClockChanged()
			wantRuns(t, e, runs, 1)

			f.JumpWall(tc.back)
			e.ClockChanged()
			waitNext(t, e, spec.Name, tc.next)
			e.Stop()
			// The stored times are in UTC; the calendar stays in local time.
			again, runs := recordingEngine(t, f.Clock(), store)
			again.Arm(spec)
			waitNext(t, again, spec.Name, tc.next)
			wantRuns(t, again, runs, 0)
		})
	}
}

// The fake clock has no monotonic reading. The real one has, and two such times
// compare as if the clock had never been set back.
func TestLastRunIsWallTime(t *testing.T) {
	now := time.Now()
	if now == now.Round(0) {
		t.Fatal("the clock has no monotonic reading")
	}
	for _, rt := range []Runtime{{LastActual: now}, {LastScheduled: now}} {
		if last := lastRun(rt); last != now.Round(0) {
			t.Fatalf("last run keeps the monotonic reading: %v", last)
		}
	}
}

// A calendar run is refused, and a startup delay passes before its retry.
func TestRetryServesDelaysThatHavePassed(t *testing.T) {
	store, spec, now := intentFixture(t)
	spec.OnCalendar = []Calendar{mustCal(t, "*-*-* 12:05")}
	spec.OnStartupSec, spec.OnStartupSecSet = 10*time.Minute, true
	f := NewFake(now)
	clk := f.Clock()
	clk.Changed = nil
	var calls atomic.Int32
	var e *Engine
	e = NewEngine(clk, store, func(event Fire) {
		if calls.Add(1) == 1 {
			e.Retry(event)
			return
		}
		e.RecordResult(event, true)
	})
	defer e.Stop()
	e.Arm(spec)
	waitNext(t, e, spec.Name, now.Add(5*time.Minute))
	f.Advance(5 * time.Minute)
	e.ClockChanged()
	e.fires.Wait()
	f.Suspend(6 * time.Minute)
	e.ClockChanged()
	waitNext(t, e, spec.Name, now.Add(24*time.Hour+5*time.Minute))
	wantRuns(t, e, &calls, 2)
}

func TestBootDelayRunsOncePerBoot(t *testing.T) {
	const boot = 12
	spec := Spec{Name: "work.timer", Unit: "work.service",
		OnBootSec: time.Minute, OnBootSecSet: true, OnUnitActiveSec: time.Hour, OnUnitActiveSecSet: true}
	other := spec
	other.Unit = "other.service"
	bootOnly := spec
	bootOnly.OnUnitActiveSec, bootOnly.OnUnitActiveSecSet = 0, false
	for _, tc := range []struct {
		name    string
		success bool // of the run before the restart
		boot    uint32
		first   Spec
		spec    Spec
		runs    int32
	}{
		{"same boot", true, boot, spec, spec, 0},
		{"failed before", false, boot, spec, spec, 1},
		{"next boot", true, boot + 1, spec, spec, 1},
		{"boot unknown", true, 0, spec, spec, 1},
		{"other target", true, boot, spec, other, 1},
		{"interval added", true, boot, bootOnly, spec, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, _, now := intentFixture(t)
			f := NewFake(now) // an hour after boot
			clk := f.Clock()
			clk.BootID = boot
			done := make(chan struct{})
			var e *Engine
			e = NewEngine(clk, store, func(event Fire) {
				if tc.success {
					f.Advance(20 * time.Minute) // a oneshot is active when it ends
					e.UnitActive(event.Unit, f.Now())
				}
				e.RecordResult(event, tc.success)
				close(done)
			})
			defer e.Stop()
			e.Arm(tc.first)
			<-done
			e.Stop()

			next := f.Now().Add(time.Hour)
			f.Advance(10 * time.Minute)
			if tc.runs != 0 {
				next = f.Now().Add(time.Hour)
			}
			clk.BootID = tc.boot
			again, runs := recordingEngine(t, clk, store)
			again.Arm(tc.spec)
			waitNext(t, again, spec.Name, next)
			wantRuns(t, again, runs, tc.runs)
		})
	}
}

// The first time passes while the state of the new timer is still being read.
func TestPersistentTimerArmedJustBeforeItsTime(t *testing.T) {
	store, spec, noon := intentFixture(t)
	midnight := noon.Add(12 * time.Hour)
	f := NewFake(midnight.Add(-time.Second))
	reading, read := make(chan struct{}), make(chan struct{})
	slow := &Store{dir: store.dir, load: func(name string) (Runtime, error) {
		close(reading)
		<-read
		return store.LoadChecked(name)
	}}
	e, runs := recordingEngine(t, f.Clock(), slow)
	e.Arm(spec)
	<-reading
	f.Advance(2 * time.Second)
	close(read)
	waitNext(t, e, spec.Name, midnight.Add(24*time.Hour))
	wantRuns(t, e, runs, 1)
}
