package manager

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/journal"
	"github.com/PLN/winunitd/internal/protocol"
)

func TestNewReleasesStoresWhenDaemonLogOpenFails(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, journal.DaemonDirName), []byte("not-dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{BaseDir: dir, Launch: &fakeLauncher{}}); err == nil {
		t.Fatal("expected daemon log open failure")
	}
	if err := os.Remove(filepath.Join(dir, journal.DaemonDirName)); err != nil {
		t.Fatal(err)
	}
	m, err := New(Config{BaseDir: dir, Launch: &fakeLauncher{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
}

func TestDaemonLogStallDoesNotBlockLifecycle(t *testing.T) {
	dir := t.TempDir()
	release := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	m, err := New(Config{
		BaseDir: dir,
		Launch:  &fakeLauncher{},
		DaemonLogWrite: func([]byte) error {
			once.Do(func() { close(entered) })
			<-release
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		unblock()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := m.CloseContext(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("daemon log did not reach the stalled sink")
	}
	if err := os.MkdirAll(m.cfg.UnitsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	writeUnit(t, m.cfg.UnitsDir(), "work.target", "[Unit]\nDescription=Owned\n")
	writeUnit(t, m.cfg.UnitsDir(), "other.target", "[Unit]\nDescription=Other\n")
	if _, err := m.Reload(); err != nil {
		t.Fatal(err)
	}
	statusDone := make(chan error, 1)
	go func() {
		st, err := m.Status("")
		if err != nil || st == nil || st.Machine == nil || len(st.Machine.DaemonEvents) == 0 || st.Machine.DaemonEvents[0].Code != journal.DaemonEventOpen {
			statusDone <- fmt.Errorf("status missed daemon events: %+v %v", st, err)
			return
		}
		statusDone <- nil
	}()
	select {
	case err := <-statusDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("machine status waited on the daemon log sink")
	}
	decision := make(chan struct{})
	go func() {
		m.mu.Lock()
		m.units["work.target"].step(core.EventStopFinished)
		m.mu.Unlock()
		close(decision)
	}()
	select {
	case <-decision:
	case <-time.After(time.Second):
		t.Fatal("rejected transition waited on the daemon log sink")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := m.Start(ctx, "other.target"); err != nil {
		t.Fatal(err)
	}
	snap, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "daemonEvents") || strings.Contains(string(raw), "daemonLogDropped") {
		t.Fatalf("snapshot included daemon-log observations: %s", raw)
	}
}

func TestStatusAndSnapshotExposeRestartBudget(t *testing.T) {
	launch := &scriptedLauncher{exitU32: uint32Ptr(7), holdAutoExit: true}
	body := "[Unit]\nFormatVersion=2\nStartLimitIntervalSec=60s\nStartLimitBurst=3\n[Service]\nExecStart=C:\\Tools\\worker.exe\nRestart=on-failure\nRestartSec=2s\nRestartBackoff=exponential\nRestartMaxDelaySec=8s\n"
	limit := "[Unit]\nStartLimitIntervalSec=60s\nStartLimitBurst=3\n[Service]\nExecStart=C:\\Tools\\worker.exe\nRestart=on-failure\nRestartSec=2s\n"
	m, clock := managerWithFake(t, launch, map[string]string{"work.service": body, "limit.service": limit})
	loaded, err := m.Status("work")
	if err != nil || loaded.Unit.RestartBudget == nil || loaded.Unit.RestartBudget.Policy != "on-failure" || loaded.Unit.RestartBudget.Burst != 3 || loaded.Unit.RestartBudget.IntervalSec != 60 || loaded.Unit.RestartBudget.MaxDelaySec != 8 || loaded.Unit.RestartBudget.StartsInWindow != 0 || loaded.Unit.RestartBudget.Remaining == nil || *loaded.Unit.RestartBudget.Remaining != 3 {
		t.Fatalf("loaded budget = %+v %v", loaded.Unit.RestartBudget, err)
	}
	crashToStartLimit(t, m, clock, launch, "limit.service", 3, 2*time.Second)
	status, err := m.Status("limit")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	view := snapshotUnit(t, snapshot, "limit.service")
	budget := status.Unit.RestartBudget
	if budget == nil || view.RestartBudget == nil || budget.Remaining == nil || view.RestartBudget.Remaining == nil {
		t.Fatalf("restart budget missing: status=%+v snapshot=%+v", status.Unit, view)
	}
	if budget.Policy != "on-failure" || budget.Burst != 3 || budget.IntervalSec != 60 || budget.StartsInWindow != 3 || *budget.Remaining != 0 {
		t.Fatalf("status budget = %+v", budget)
	}
	if view.RestartBudget.Policy != budget.Policy || view.RestartBudget.Burst != budget.Burst || view.RestartBudget.IntervalSec != budget.IntervalSec || view.RestartBudget.StartsInWindow != budget.StartsInWindow || *view.RestartBudget.Remaining != *budget.Remaining {
		t.Fatalf("snapshot budget = %+v status=%+v", view.RestartBudget, budget)
	}
	if view.LoadState != status.Unit.LoadState || view.ActiveState != "failed" || view.Health == "" || view.Health != status.Unit.Health || view.Error == "" || view.Error != status.Unit.Error || view.Reason != core.ReasonStartLimit || view.InvocationID == "" || view.InvocationID != status.Unit.InvocationID || view.ConfigRevision == "" || view.ConfigRevision != status.Unit.ConfigRevision || view.InvocationConfigRevision != status.Unit.InvocationConfigRevision || view.LastOperationID == "" || view.LastOperationID != status.Unit.LastOperationID {
		t.Fatalf("identity/lifecycle mismatch\nstatus=%+v\nsnapshot=%+v", status.Unit, view)
	}
	*view.RestartBudget.Remaining = 99
	again, err := m.Snapshot()
	if err != nil || snapshotUnit(t, again, "limit.service").RestartBudget == nil || *snapshotUnit(t, again, "limit.service").RestartBudget.Remaining != 0 {
		t.Fatal("published restart budget aliased manager state")
	}
}

func TestTimerStorageStaysOnStatusAndListTimers(t *testing.T) {
	m, clock := managerWithFake(t, &fakeLauncher{}, map[string]string{
		"work.timer":   "[Timer]\nOnStartupSec=1s\n",
		"work.service": "[Service]\nExecStart=C:\\Tools\\work.exe\n",
	})
	if _, err := m.Start(context.Background(), "work.timer"); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	var storage, schedule string
	waitCond(t, func() bool {
		st, err := m.Status("work.timer")
		listed, listErr := m.ListTimers()
		if err != nil || listErr != nil || st.Unit == nil || len(listed.Timers) != 1 {
			return false
		}
		if st.Unit.TimerStorageState == "" || listed.Timers[0].StorageState != st.Unit.TimerStorageState || listed.Timers[0].ScheduleState != st.Unit.TimerScheduleState {
			return false
		}
		storage, schedule = st.Unit.TimerStorageState, st.Unit.TimerScheduleState
		return true
	})
	if storage == "" || schedule == "" {
		t.Fatalf("timer storage was not visible on status and list-timers: %s/%s", storage, schedule)
	}
	snapshot, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "timerStorage") || strings.Contains(string(raw), "storageState") || strings.Contains(string(raw), "scheduleState") {
		t.Fatalf("snapshot included timer storage: %s", raw)
	}
}

func uint32Ptr(n uint32) *uint32 { return &n }

// Status shows the events that still matter: not a repaired problem, and
// nothing from before the previous run.
func TestStatusLeavesOutRepairedProblems(t *testing.T) {
	dir := t.TempDir()
	units := filepath.Join(dir, "units")
	if err := os.MkdirAll(units, 0o755); err != nil {
		t.Fatal(err)
	}
	const limited = "[Unit]\nStartLimitIntervalSec=1h\nStartLimitBurst=1\n[Service]\nExecStart=C:\\Tools\\limited.exe\nRestart=on-failure\n"
	writeUnit(t, units, "limited.service", limited)
	writeUnit(t, units, "typo.service", "[Service]\nExecStrat=C:\\Tools\\typo.exe\n")
	run := func() *Manager {
		m, err := New(Config{BaseDir: dir, Launch: &scriptedLauncher{exitNth: map[int]int{0: 2}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Close)
		if _, err := m.Reload(); err != nil {
			t.Fatal(err)
		}
		return m
	}
	count := func(m *Manager, code string) (n int) {
		for _, ev := range machineStatus(t, m).DaemonEvents {
			if ev.Code == code {
				n++
			}
		}
		return n
	}

	m := run()
	if _, err := m.Enable("limited"); err != nil {
		t.Fatal(err)
	}
	if n := count(m, journal.DaemonEventConfigurationWarning); n != 1 {
		t.Fatalf("%d configuration warnings after the load and an enable", n)
	}
	writeUnit(t, units, "typo.service", "[Service]\nExecStart=C:\\Tools\\typo.exe\n")
	if _, err := m.Reload(); err != nil {
		t.Fatal(err)
	}
	if n := count(m, journal.DaemonEventConfigurationWarning); n != 0 {
		t.Fatalf("%d configuration warnings after the repair", n)
	}

	if _, err := m.Start(context.Background(), "limited"); err != nil {
		t.Fatal(err)
	}
	waitCond(t, func() bool { return count(m, journal.DaemonEventStartLimit) == 1 })
	if _, err := m.Start(context.Background(), "typo"); err != nil {
		t.Fatal(err)
	}
	if n := count(m, journal.DaemonEventStartLimit); n != 1 {
		t.Fatalf("the start of another unit left %d start limits", n)
	}
	m.Close()

	m = run()
	if n := count(m, journal.DaemonEventStartLimit); n != 1 {
		t.Fatalf("%d start limits from the previous run", n)
	}
	m.Close()
	m = run()
	if opens, limits := count(m, journal.DaemonEventOpen), count(m, journal.DaemonEventStartLimit); opens != 2 || limits != 0 {
		t.Fatalf("from two runs ago: %d opens, %d start limits", opens, limits)
	}
}

func TestStatusDropsAStartLimitOnceTheUnitStarts(t *testing.T) {
	m := managerWith(t, &scriptedLauncher{exitNth: map[int]int{0: 2}}, map[string]string{
		"limited.service": "[Unit]\nStartLimitIntervalSec=1h\nStartLimitBurst=1\n[Service]\nExecStart=C:\\Tools\\limited.exe\nRestart=on-failure\n",
	})
	limits := func() bool {
		return slices.ContainsFunc(machineStatus(t, m).DaemonEvents, func(ev protocol.DaemonEvent) bool {
			return ev.Code == journal.DaemonEventStartLimit
		})
	}
	if _, err := m.Start(context.Background(), "limited"); err != nil {
		t.Fatal(err)
	}
	waitCond(t, limits)
	if _, err := m.Start(context.Background(), "limited"); err != nil {
		t.Fatal(err)
	}
	if limits() {
		t.Fatal("status still shows the start limit of a unit that runs again")
	}
}

// A previous run that ended badly is one event, after the warnings of the
// first load. A user manager is normally ended without a close record.
func TestFirstLoadReportsHowThePreviousRunEnded(t *testing.T) {
	const crash = "previous run crashed: panic: boom; trace in daemon"
	const unclosed = "previous run ended without closing (killed, power loss, or no trace could be written)"
	for _, tc := range []struct {
		name      string
		codes     []string // what the previous run recorded
		crash     string
		userScope bool
		want      string
	}{
		{name: "first run"},
		{name: "clean", codes: []string{journal.DaemonEventOpen, journal.DaemonEventClose, journal.DaemonEventStopFailed}},
		{name: "killed", codes: []string{journal.DaemonEventOpen, journal.DaemonEventConfigurationWarning}, want: unclosed},
		{name: "crashed", codes: []string{journal.DaemonEventOpen}, crash: crash, want: crash},
		{name: "user manager ended", codes: []string{journal.DaemonEventOpen}, userScope: true},
		{name: "user manager crashed", codes: []string{journal.DaemonEventOpen}, crash: crash, userScope: true, want: crash},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			before, err := journal.OpenDaemonLog(dir, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, code := range tc.codes {
				before.Record(journal.DaemonEvent{Code: code})
			}
			if err := before.CloseContext(context.Background()); err != nil {
				t.Fatal(err)
			}
			units := filepath.Join(dir, "units")
			if err := os.MkdirAll(units, 0o755); err != nil {
				t.Fatal(err)
			}
			writeUnit(t, units, "typo.service", "[Service]\nExecStrat=C:\\Tools\\typo.exe\n")
			m, err := New(Config{BaseDir: dir, Launch: &fakeLauncher{}, PreviousCrash: tc.crash, UserScope: tc.userScope})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(m.Close)
			for range 2 {
				if _, err := m.Reload(); err != nil {
					t.Fatal(err)
				}
			}
			previous := func() string {
				var got []string
				for _, ev := range machineStatus(t, m).DaemonEvents {
					if strings.HasPrefix(ev.Reason, "previous run") {
						got = append(got, ev.Reason)
					}
				}
				return strings.Join(got, "\n")
			}
			// Until the control pipe is taken, that run can still be going.
			if got := previous(); got != tc.crash {
				t.Fatalf("events %q before the control pipe, want %q", got, tc.crash)
			}
			if !tc.userScope {
				m.ReportUnclosedRun()
			}
			if got := previous(); got != tc.want {
				t.Fatalf("events %q, want %q", got, tc.want)
			}
		})
	}
}
