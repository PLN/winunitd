package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/timers"
)

const loopService = "[Unit]\nStartLimitBurst=0\n[Service]\nExecStart=C:\\Tools\\work.exe\nRestart=always\nRestartSec=2s\n"

// historyLines returns the daemon lines of work.service after waiting until
// the last one is want: notes are written in the background.
func historyLines(t *testing.T, m *Manager, want string) []protocol.LogEntry {
	t.Helper()
	var lines []protocol.LogEntry
	deadline := time.Now().Add(10 * time.Second)
	for {
		logs, err := m.Logs(protocol.LogsParams{Unit: "work"})
		if err != nil {
			t.Fatal(err)
		}
		lines = lines[:0]
		for _, e := range logs.Entries {
			if e.Stream == "daemon" {
				lines = append(lines, e)
			}
		}
		if n := len(lines); n != 0 && strings.HasPrefix(lines[n-1].Message, want) {
			return lines
		}
		if time.Now().After(deadline) {
			t.Fatalf("history lacks %q:\n%s", want, historyText(lines))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func historyText(lines []protocol.LogEntry) string {
	var text []string
	for _, e := range lines {
		text = append(text, e.Message)
	}
	return strings.Join(text, "\n")
}

func currentProc(m *Manager) *fakeProc {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, _ := m.units["work.service"].proc.(*fakeProc)
	return p
}

// crashOnce ends the running process and lets the automatic restart happen.
func crashOnce(t *testing.T, m *Manager, clock *timers.Fake, code uint32) {
	t.Helper()
	old := currentProc(m)
	old.die(code)
	waitSub(t, m, "work.service", core.SubAutoRestart)
	advanceRestart(t, clock, 2*time.Second)
	waitCond(t, func() bool {
		p := currentProc(m)
		return p != nil && p != old && unitStatus(t, m).ActiveState == "active"
	})
}

func TestUnitHistoryOfACrashAndRestart(t *testing.T) {
	m, clock := managerWithFake(t, &fakeLauncher{}, map[string]string{"work.service": loopService})
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	first := unitStatus(t, m)
	if first.StartedAt == "" || first.Restarts != 0 || first.LastExitAt != "" || first.LastExitCode != nil {
		t.Fatalf("after the start: %+v", first)
	}
	clock.Advance(5 * time.Second)
	exitAt := clock.Clock().Now().UTC().Format(time.RFC3339Nano)
	crashOnce(t, m, clock, 42)
	st := unitStatus(t, m)
	if st.LastExitCode == nil || *st.LastExitCode != 42 || st.LastExitReason != "exit status 42" || st.LastExitAt != exitAt {
		t.Fatalf("last exit: %+v", st)
	}
	if st.Restarts != 1 || st.StartedAt <= first.StartedAt || st.Error != "" {
		t.Fatalf("restarted unit: %+v", st)
	}
	lines := historyLines(t, m, "started: pid 1; restart 1")
	if got := historyText(lines); got != "started: pid 1\nexited: exit status 42\nrestart in 2s\nstarted: pid 1; restart 1" {
		t.Fatalf("history:\n%s", got)
	}
	if lines[0].Timestamp != first.StartedAt || lines[1].Timestamp != exitAt {
		t.Fatalf("times differ from the status: %+v", lines[:2])
	}
	if lines[1].InvocationID != first.InvocationID || lines[3].InvocationID != st.InvocationID {
		t.Fatalf("invocations: %+v", lines)
	}

	// Code 0 is a known code. A stop keeps the count and a start by hand clears it.
	crashOnce(t, m, clock, 0)
	if st := unitStatus(t, m); st.LastExitCode == nil || *st.LastExitCode != 0 || st.LastExitReason != "exit status 0" {
		t.Fatalf("exit 0: %+v", st)
	}
	if _, err := m.Stop("work"); err != nil {
		t.Fatal(err)
	}
	if st := unitStatus(t, m); st.Restarts != 2 || st.LastExitReason != "stopped by request" {
		t.Fatalf("stopped unit: %+v", st)
	}
	lines = historyLines(t, m, "stopped by request")
	if stopped := lines[len(lines)-1]; stopped.InvocationID != unitStatus(t, m).InvocationID {
		t.Fatalf("stop line: %+v", stopped)
	}
	// A second stop has nothing to stop: no line, and the last exit stays.
	stopped := unitStatus(t, m)
	if _, err := m.Stop("work"); err != nil {
		t.Fatal(err)
	}
	if st := unitStatus(t, m); st.LastExitAt != stopped.LastExitAt {
		t.Fatalf("an empty stop changed the last exit: %+v", st)
	}
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	if st := unitStatus(t, m); st.Restarts != 0 {
		t.Fatalf("restarts after a start by hand: %d", st.Restarts)
	}
	lines = historyLines(t, m, "started: pid 1")
	if n := strings.Count(historyText(lines), "stopped by request"); n != 1 {
		t.Fatalf("%d stop lines:\n%s", n, historyText(lines))
	}
}

func TestUnitHistoryBoundsARestartLoop(t *testing.T) {
	m, clock := managerWithFake(t, &fakeLauncher{}, map[string]string{"work.service": loopService})
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	for range 50 {
		crashOnce(t, m, clock, 1)
		clock.Advance(time.Second)
	}
	// The next exit is more than ten minutes after the lines stopped.
	clock.Advance(50 * time.Second)
	for range 10 {
		crashOnce(t, m, clock, 7)
		clock.Advance(50 * time.Second)
	}
	lines := historyLines(t, m, "restarted ")
	// Five rounds and the first start, the end of the fifth, and one summary.
	if len(lines) != 1+5*3+2+1 {
		t.Fatalf("%d lines:\n%s", len(lines), historyText(lines))
	}
	summary := lines[len(lines)-1].Message
	if !strings.Contains(summary, " times since ") || !strings.HasSuffix(summary, "; last exit: exit status 7") {
		t.Fatalf("summary %q", summary)
	}

	// A run of a minute ends the loop, also when that run never ends.
	waitCond(t, func() bool { return clock.WaitingAt(10 * time.Second) })
	clock.Advance(10 * time.Second)
	historyLines(t, m, "running since ")
	before := len(historyLines(t, m, "running since "))
	crashOnce(t, m, clock, 3)
	lines = historyLines(t, m, "started: pid 1; restart 61")
	if len(lines) != before+3 {
		t.Fatalf("%d lines after the loop, want 3 more than %d:\n%s", len(lines), before, historyText(lines))
	}
}

// Starts that fail are quick runs, also after a run of a day, and the tail of
// a loop is written when a stop ends it.
func TestUnitHistoryBoundsFailedStarts(t *testing.T) {
	launch := &missingProgramLauncher{}
	m, clock := managerWithFake(t, launch, map[string]string{"work.service": loopService})
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	first := unitStatus(t, m)
	clock.Advance(24 * time.Hour)
	launch.refuse.Store(true)
	currentProc(m).die(9)
	for n := uint64(1); n <= 20; n++ {
		advanceRestart(t, clock, 2*time.Second)
		waitCond(t, func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			rt := m.units["work.service"]
			return rt.history.restarts == n && rt.sub == core.SubAutoRestart
		})
	}
	if st := unitStatus(t, m); st.LastExitCode == nil || *st.LastExitCode != 9 || st.StartedAt != first.StartedAt {
		t.Fatalf("a start without a process changed the last exit: %+v", st)
	}
	if _, err := m.Stop("work"); err != nil {
		t.Fatal(err)
	}
	lines := historyLines(t, m, "stopped by request")
	text := historyText(lines)
	if n := strings.Count(text, "start failed: work.exe is missing"); n != 6 { // five and the summary
		t.Fatalf("%d failed starts:\n%s", n, text)
	}
	if !strings.Contains(text, "restarted 15 times since ") || !strings.Contains(text, "; last start failed: work.exe is missing\nstopped by request") {
		t.Fatalf("no summary at the end:\n%s", text)
	}
}

type missingProgramLauncher struct {
	fakeLauncher
	refuse atomic.Bool
}

func (l *missingProgramLauncher) Start(ctx context.Context, spec runtime.StartSpec) (runtime.Process, error) {
	if l.refuse.Load() {
		return nil, errors.New("work.exe is missing")
	}
	return l.fakeLauncher.Start(ctx, spec)
}

// A loop whose last exit is not restarted still says how it ended. A timer
// start after it is no part of the loop, and no restart.
func TestUnitHistoryTellsTheEndOfALoop(t *testing.T) {
	m, clock := managerWithFake(t, &fakeLauncher{}, map[string]string{
		"work.service": strings.Replace(loopService, "Restart=always", "Restart=on-failure", 1),
		"work.timer":   "[Timer]\nOnStartupSec=1h\n",
	})
	for _, name := range []string{"work.timer", "work"} {
		if _, err := m.Start(context.Background(), name); err != nil {
			t.Fatal(err)
		}
	}
	for range 8 {
		crashOnce(t, m, clock, 1)
	}
	currentProc(m).die(0)
	lines := historyLines(t, m, "exited: exit status 0")
	if text := historyText(lines); !strings.Contains(text, "restarted 3 times since ") {
		t.Fatalf("history:\n%s", text)
	}
	fireWorkTimer(m)
	waitState(t, m, "work.service", core.Active)
	after := historyLines(t, m, "started: pid 1")
	if len(after) != len(lines)+1 || after[len(lines)].Message != "started: pid 1" {
		t.Fatalf("after the timer start:\n%s", historyText(after))
	}
}

func fireWorkTimer(m *Manager) {
	m.mu.Lock()
	event := timers.Fire{Name: "work.timer", Unit: "work.service", Token: m.units["work.timer"].timer.token}
	m.mu.Unlock()
	m.onTimerElapsed(event)
}

// A timer start can find the ended process before its watcher does. The exit
// belongs to the old invocation, also in a loop.
func TestUnitHistoryTellsAnExitFoundByTheNextStart(t *testing.T) {
	m, clock := managerWithFake(t, &fakeLauncher{}, map[string]string{
		"work.service": loopService,
		"work.timer":   "[Timer]\nOnStartupSec=1h\n",
	})
	for _, name := range []string{"work.timer", "work"} {
		if _, err := m.Start(context.Background(), name); err != nil {
			t.Fatal(err)
		}
	}
	for range 8 {
		crashOnce(t, m, clock, 1)
	}
	old := unitStatus(t, m)
	m.mu.Lock()
	rt := m.units["work.service"]
	planned := &plannedStart{
		origin: &timerOrigin{name: "work.timer", token: m.units["work.timer"].timer.token},
		unit:   rt.unit, revision: rt.configRevision, record: rt, stopEpoch: rt.stopEpoch, gen: rt.gen,
	}
	m.mu.Unlock()
	unlock := m.ops.lock("work.service") // keeps the watcher waiting
	currentProc(m).die(42)
	err := m.launchUnitOwnedOp(context.Background(), "work.service", planned, nil)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	var lines []protocol.LogEntry
	waitCond(t, func() bool {
		lines = historyLines(t, m, "")
		return strings.HasSuffix(historyText(lines), "\nexited: exit status 42\nstarted: pid 1")
	})
	if exit := lines[len(lines)-2]; exit.InvocationID != old.InvocationID {
		t.Fatalf("exit of %s: %+v", old.InvocationID, exit)
	}
	if st := unitStatus(t, m); st.LastExitCode == nil || *st.LastExitCode != 42 {
		t.Fatalf("last exit: %+v", st)
	}
}

// Nothing is left to tell the rest of a loop once its unit is removed.
func TestUnitHistoryOfAUnitRemovedInALoop(t *testing.T) {
	m, clock := managerWithFake(t, &fakeLauncher{}, map[string]string{"work.service": loopService})
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		crashOnce(t, m, clock, 1)
	}
	currentProc(m).die(1)
	waitSub(t, m, "work.service", core.SubAutoRestart)
	if err := os.Remove(filepath.Join(m.cfg.UnitsDir(), "work.service")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Reload(); err != nil {
		t.Fatal(err)
	}
	var text []byte
	waitCond(t, func() bool {
		text, _ = os.ReadFile(filepath.Join(m.journal.Dir(), "work.service.log"))
		return strings.Contains(string(text), "restarted 3 times since ")
	})
}

// A restart that waits for an overrunning ExecStop is still part of the loop.
func TestUnitHistoryOfALoopWithDelayedRestarts(t *testing.T) {
	launch := &cooperativeLauncher{mode: "cooperate"}
	m, clock := managerWithFake(t, launch, map[string]string{
		"work.service": loopService + "ExecStop=C:\\Tools\\stop.exe\nTimeoutStopSec=5s\n",
	})
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		crashOnce(t, m, clock, 1)
	}
	before := historyText(historyLines(t, m, "restart in 2s"))
	overrun := func() (release func()) {
		launch.mode, launch.entered, launch.release = "late", make(chan struct{}), make(chan struct{})
		currentProc(m).die(42)
		<-launch.entered
		clock.Advance(4 * time.Second)
		waitCond(t, func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			rt := m.units["work.service"]
			return rt.state == core.Failed && rt.proc == nil && rt.cleanup == cleanupHelper
		})
		return func() { close(launch.release) }
	}
	for range 3 {
		overrun()()
		waitSub(t, m, "work.service", core.SubAutoRestart)
		advanceRestart(t, clock, 2*time.Second)
		waitState(t, m, "work.service", core.Active)
	}
	// A stop that takes the restart away ends the loop.
	release := overrun()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, _ = m.StopContext(ctx, "work") // accepted; it waits for the helper
	release()
	lines := historyLines(t, m, "exited: exit status 42; ExecStop ")
	after := strings.Split(strings.TrimPrefix(historyText(lines), before+"\n"), "\n")
	if len(after) != 2 || !strings.HasPrefix(after[0], "restarted 6 times since ") {
		t.Fatalf("after the first lines:\n%s", strings.Join(after, "\n"))
	}
}

// A unit that is being ended is not reported as running after its minute.
func TestUnitHistoryOfAWatchdogStopInALoop(t *testing.T) {
	launch := &cooperativeLauncher{mode: "cooperate"}
	m, clock := managerWithFake(t, launch, map[string]string{
		"work.service": loopService + "ExecStop=C:\\Tools\\stop.exe\nTimeoutStopSec=5min\nWatchdogSec=1h\n",
	})
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		crashOnce(t, m, clock, 1)
	}
	waitCond(t, func() bool { return clock.WaitingAt(loopRun) })
	m.mu.Lock()
	rt := m.units["work.service"]
	owner := runtimeIdentity{name: "work.service", record: rt, gen: rt.gen}
	m.mu.Unlock()
	launch.mode, launch.entered, launch.release = "late", make(chan struct{}), make(chan struct{})
	go m.onWatchdogTimeout(owner)
	<-launch.entered
	clock.Advance(loopRun)
	time.Sleep(50 * time.Millisecond) // the line that must not come
	close(launch.release)
	currentProc(m).die(1)
	waitSub(t, m, "work.service", core.SubAutoRestart)
	text := ""
	waitCond(t, func() bool {
		text = historyText(historyLines(t, m, "restart in 2s"))
		return strings.Contains(text, "ended: watchdog timed out")
	})
	if strings.Contains(text, "running since") {
		t.Fatalf("history:\n%s", text)
	}
}

// Windows tells the code of a process only after its end has been waited for,
// which is later than a failed start sees that it has gone.
func TestUnitHistoryKnowsTheCodeOfAnEarlyExit(t *testing.T) {
	m := managerWith(t, nil, map[string]string{
		"work.service": "[Service]\nType=notify\nExecStart=" + os.Getenv("ComSpec") + " /d /c exit 42\nTimeoutStartSec=30s\n",
	})
	if _, err := m.Start(context.Background(), "work"); err == nil {
		t.Fatal("the start succeeded")
	}
	if st := unitStatus(t, m); st.LastExitCode == nil || *st.LastExitCode != 42 {
		t.Fatalf("last exit: %+v", st)
	}
}

// A process that could not be ended has not ended. Its exit is told once, when
// it comes, and the retry of the cleanup tells no second end.
func TestUnitHistoryOfAProcessThatCouldNotBeEnded(t *testing.T) {
	launch := &failedStopLauncher{}
	m := managerWith(t, launch, map[string]string{"work.service": loopService + "WatchdogSec=1h\n"})
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	rt := m.units["work.service"]
	owner := runtimeIdentity{name: "work.service", record: rt, gen: rt.gen}
	m.mu.Unlock()
	m.onWatchdogTimeout(owner)
	historyLines(t, m, "could not be ended: watchdog timed out")
	if st := unitStatus(t, m); st.LastExitAt != "" {
		t.Fatalf("a live process has an exit: %+v", st)
	}
	launch.proc.Process.(*fakeProc).die(42)
	historyLines(t, m, "exited: exit status 42")
	launch.proc.fail.Store(false)
	if _, err := m.Stop("work"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { launch.proc.fail.Store(false) })
	lines := historyLines(t, m, "started: pid 1")
	if len(lines) != 4 {
		t.Fatalf("history:\n%s", historyText(lines))
	}
	if st := unitStatus(t, m); st.LastExitCode == nil || *st.LastExitCode != 42 {
		t.Fatalf("last exit: %+v", st)
	}
}

// A launch that failed before it had a process leaves handles, not an exit.
func TestUnitHistoryOfAStartWithoutAProcess(t *testing.T) {
	launch := &bootstrapCleanupLauncher{}
	m := managerWith(t, launch, map[string]string{"work.service": loopService})
	if _, err := m.Start(context.Background(), "work"); err == nil {
		t.Fatal("the start succeeded")
	}
	launch.proc.fail.Store(false)
	if _, err := m.Stop("work"); err != nil {
		t.Fatal(err)
	}
	if st := unitStatus(t, m); st.StartedAt != "" || st.LastExitAt != "" {
		t.Fatalf("status: %+v", st)
	}
	if lines := historyLines(t, m, "start failed: "); len(lines) != 1 {
		t.Fatalf("history:\n%s", historyText(lines))
	}
}

// Windows can end a service itself, and a stop can fail for a unit that is not
// active.
func TestUnitHistoryOfAWindowsService(t *testing.T) {
	clock := timers.NewFake(time.Now())
	scm := &stubbornSCM{fakeSCM: newFakeSCM("work")}
	m := managerWithSCMClock(t, &fakeLauncher{}, scm.fakeSCM, clock.Clock(), map[string]string{
		"work.service": "[Service]\nType=scm\nServiceName=work\n",
	})
	m.scm = scm
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	scm.set("work", runtime.SCMStopped, 0)
	driveNativeUntil(t, clock, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.units["work.service"].state == core.Inactive
	})
	historyLines(t, m, "the service ended outside winunitd")

	scm.set("work", runtime.SCMRunning, 1)
	if _, err := m.Stop("work"); err == nil {
		t.Fatal("the stop succeeded")
	}
	historyLines(t, m, "stop failed: access is denied")
}

type stubbornSCM struct{ *fakeSCM }

func (*stubbornSCM) Stop(context.Context, string, time.Duration) (runtime.SCMStatus, error) {
	return runtime.SCMStatus{State: runtime.SCMRunning}, errors.New("access is denied")
}

// An exit whose ExecStop overruns leaves the unit failed with cleanup pending;
// it was an exit all the same.
func TestUnitHistoryKeepsAnExitWithPendingCleanup(t *testing.T) {
	launch := &cooperativeLauncher{mode: "hung-output"}
	m := managerWith(t, launch, map[string]string{"work.service": strings.ReplaceAll(cooperativeService, "TimeoutStopSec=5s", "TimeoutStopSec=200ms")})
	defer func() {
		launch.guard.Lock()
		defer launch.guard.Unlock()
		if launch.output != nil {
			_ = launch.output.Close()
		}
	}()
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	launch.guard.Lock()
	main := launch.main
	launch.guard.Unlock()
	main.die(42)
	lines := historyLines(t, m, "exited: exit status 42; ExecStop")
	if st := unitStatus(t, m); st.LastExitAt != lines[len(lines)-1].Timestamp || st.LastExitCode == nil || *st.LastExitCode != 42 || !strings.HasPrefix(st.LastExitReason, "exit status 42; ExecStop") {
		t.Fatalf("last exit: %+v", st)
	}
}

// A sign-out is one line, and an attempt that never got an invocation does not
// carry the previous one.
func TestUnitHistoryOfASignOut(t *testing.T) {
	launch := &sessionLauncher{logon: runtime.LogonSession, session: 2}
	m := sessionUnitManager(t, sessionService+"Restart=no\n", launch, nil)
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	m.SessionSignedOut(2)
	reason := "session 2, whose logon this invocation used, signed out"
	lines := historyLines(t, m, "ended: "+reason)
	if text := historyText(lines); strings.Count(text, reason) != 1 {
		t.Fatalf("history:\n%s", text)
	}
	if st := unitStatus(t, m); st.LastExitReason != reason {
		t.Fatalf("last exit: %+v", st)
	}
}

func TestUnitHistoryOfTargetsAndOneshots(t *testing.T) {
	m := managerWith(t, &fakeLauncher{}, map[string]string{
		"work.service": "[Service]\nType=oneshot\nExecStart=C:\\Tools\\work.exe\n",
		"group.target": "[Unit]\nDescription=Group\n",
	})
	for range 2 {
		if _, err := m.Start(context.Background(), "group.target"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Start(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	if text := historyText(historyLines(t, m, "exited: ")); text != "started: pid 1\nexited: exit status 0" {
		t.Fatalf("oneshot:\n%s", text)
	}
	if st := unitStatus(t, m); st.StartedAt == "" || st.LastExitCode == nil || *st.LastExitCode != 0 {
		t.Fatalf("oneshot status: %+v", st)
	}
	logs, err := m.Logs(protocol.LogsParams{Unit: "group.target"})
	if err != nil || len(logs.Entries) != 1 || logs.Entries[0].Message != "started" || logs.Entries[0].InvocationID != "" {
		t.Fatalf("target: %+v, %v", logs, err)
	}
}

// programOutput leaves out the lines the manager wrote itself.
func programOutput(entries []protocol.LogEntry) []protocol.LogEntry {
	var output []protocol.LogEntry
	for _, entry := range entries {
		if entry.Stream != "daemon" {
			output = append(output, entry)
		}
	}
	return output
}
