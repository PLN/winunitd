package manager

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/unit"
)

// After= lets the service start before the timer is armed.
func TestTimerCountsFromStartBeforeItsArm(t *testing.T) {
	launch := &fakeLauncher{}
	m, clock := managerWithFake(t, launch, map[string]string{
		"work.service": "[Service]\nType=oneshot\nExecStart=C:\\Tools\\work.exe\n",
		"work.timer":   "[Unit]\nWants=work.service\nAfter=work.service\n[Timer]\nOnUnitActiveSec=1h\n",
	})
	waitNext := func(want time.Time) {
		t.Helper()
		waitCond(t, func() bool { return m.engine.Status("work.timer").Next.Equal(want) })
	}
	started := clock.Now()
	if _, err := m.Start(context.Background(), "work.timer"); err != nil {
		t.Fatal(err)
	}
	waitNext(started.Add(time.Hour))

	// A restart of the timer after the hour has passed runs the service at once.
	if _, err := m.Stop("work.timer"); err != nil {
		t.Fatal(err)
	}
	clock.Advance(90 * time.Minute)
	writeUnit(t, m.cfg.UnitsDir(), "work.timer", "[Timer]\nOnUnitActiveSec=1h\n") // does not start it itself
	if res, err := m.Reload(); err != nil || len(res.Errors) != 0 {
		t.Fatal(res, err)
	}
	if _, err := m.Start(context.Background(), "work.timer"); err != nil {
		t.Fatal(err)
	}
	waitNext(started.Add(150 * time.Minute))
	if n := len(launch.units()); n != 2 {
		t.Fatalf("service started %d times, want 2", n)
	}
}

func TestVerifyKnowsBuiltinTargets(t *testing.T) {
	for _, target := range builtinTargets {
		if !unit.BuiltinTarget(target.name, false) {
			t.Errorf("%s is unknown", target.name)
		}
	}
	for _, target := range userBuiltinTargets {
		if !unit.BuiltinTarget(target.name, true) || unit.BuiltinTarget(target.name, false) {
			t.Errorf("%s is not a target of user managers only", target.name)
		}
	}
}

func TestTimerShowsItsFailedActivation(t *testing.T) {
	launch := &scriptedLauncher{exitNth: map[int]int{0: 3, 1: 0}}
	m, clock := managerWithFake(t, launch, map[string]string{
		"backup.timer": "[Timer]\nOnCalendar=*-*-* 13:00\nOnCalendar=*-*-* 14:00\nOnCalendar=*-*-* 15:00\n",
	})
	verify := func() string {
		t.Helper()
		got, err := m.Verify("backup.timer")
		if err != nil {
			t.Fatal(err)
		}
		if got.OK {
			return ""
		}
		return got.Issues[len(got.Issues)-1].Message
	}
	if got := verify(); got != "missing unit backup.service" {
		t.Fatalf("verify without the service: %q", got)
	}
	if _, err := m.Start(context.Background(), "backup.timer"); err != nil {
		t.Fatal(err)
	}
	next := clock.Now().Add(time.Hour)
	elapse := func() {
		t.Helper()
		waitCond(t, func() bool { return m.engine.Status("backup.timer").Next.Equal(next) })
		clock.Advance(time.Hour)
		m.ClockChanged()
		next = next.Add(time.Hour)
	}
	wantFailure := func(reason string) {
		t.Helper()
		at := formatTimerStamp(clock.Now())
		var st *protocol.UnitStatus
		waitCond(t, func() bool {
			got, err := m.Status("backup.timer")
			if err != nil {
				t.Fatal(err)
			}
			st = got.Unit
			return st.TimerLastFailureAt == at
		})
		list, err := m.ListTimers()
		if err != nil || len(list.Timers) != 1 {
			t.Fatal(list, err)
		}
		if !strings.Contains(st.TimerLastFailure, reason) || st.ActiveState != "active" ||
			list.Timers[0].TimerLastFailure != st.TimerLastFailure || list.Timers[0].TimerLastFailureAt != at {
			t.Fatalf("status %+v, list-timers %+v", st, list.Timers[0])
		}
		waitCond(t, func() bool {
			logs, err := m.Logs(protocol.LogsParams{Unit: "backup.timer"})
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range logs.Entries {
				if entry.Message == "activation of backup.service failed: "+st.TimerLastFailure {
					return true
				}
			}
			return false
		})
	}
	elapse()
	wantFailure("backup.service")

	// The armed timer works as soon as its service is there.
	writeUnit(t, m.cfg.UnitsDir(), "backup.service", "[Service]\nType=oneshot\nExecStart=C:\\Tools\\backup.exe\n")
	if res, err := m.Reload(); err != nil || len(res.Errors) != 0 {
		t.Fatal(res, err)
	}
	if got := verify(); got != "" {
		t.Fatalf("verify with the service: %q", got)
	}
	elapse()
	wantFailure("exit status 3")
	elapse()
	waitCond(t, func() bool {
		st, err := m.Status("backup.timer")
		return err == nil && st.Unit.TimerLastFailure == "" && st.Unit.TimerLastFailureAt == ""
	})
}

// Nobody was signed in at the boot run, so it is still due.
func TestBootRunSkippedByConditionStaysDue(t *testing.T) {
	var signedIn atomic.Bool
	m, launch := userTestManager(t, signedIn.Load, map[string]string{
		"work.service": "[Unit]\nRequiresInteractiveSession=yes\n[Service]\nType=oneshot\nExecStart=C:\\Tools\\work.exe\n",
		"work.timer":   "[Timer]\nOnBootSec=1s\nOnCalendar=daily\nPersistent=yes\n",
	})
	arm := func() {
		t.Helper()
		if _, err := m.Start(context.Background(), "work.timer"); err != nil {
			t.Fatal(err)
		}
	}
	arm()
	waitCond(t, func() bool { return m.engine.Status("work.timer").Activation.Result == "success" })
	if n := len(launch.units()); n != 0 {
		t.Fatalf("service started %d times without a session", n)
	}
	if _, err := m.Stop("work.timer"); err != nil {
		t.Fatal(err)
	}
	signedIn.Store(true)
	arm()
	waitCond(t, func() bool { return len(launch.units()) == 1 })
}
