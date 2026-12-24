//go:build windows

package runtime

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

func TestTaskProxyThrowawayTask(t *testing.T) {
	exe, args := ThrowawayKeepAliveExec()
	name := installThrowawayTask(t, exe, args)
	ts := DefaultTaskScheduler()
	ctx := context.Background()

	st, err := ts.Start(ctx, name, 15*time.Second)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if st.ActiveState() != "active" {
		t.Fatalf("after start: %+v", st)
	}

	again, err := ts.Start(ctx, name, 15*time.Second)
	if err != nil {
		t.Fatalf("already-running start: %v", err)
	}
	if again.ActiveState() != "active" {
		t.Fatalf("already-running: %+v", again)
	}

	q, err := ts.Query(name)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if q.ActiveState() != "active" {
		t.Fatalf("query after start: %+v", q)
	}

	stopped, err := ts.Stop(ctx, name, 15*time.Second)
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if stopped.ActiveState() != "inactive" {
		t.Fatalf("after stop: %+v", stopped)
	}

	againStop, err := ts.Stop(ctx, name, 15*time.Second)
	if err != nil {
		t.Fatalf("already-stopped stop: %v", err)
	}
	if againStop.ActiveState() != "inactive" {
		t.Fatalf("already-stopped: %+v", againStop)
	}
}

// What Windows shows of a run that is over is all a start has to go by when the
// task ended between two looks.
func TestTaskProxyLastRun(t *testing.T) {
	name := installThrowawayTask(t, `C:\Windows\System32\cmd.exe`, "/d /c exit 3")
	look := func() (run taskRun) {
		t.Helper()
		if err := withRegisteredTask(context.Background(), name, func(task taskObject) error {
			var err error
			run, err = task.lastRun()
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return run
	}
	if run := look(); run.result != schedSTaskHasNotRun {
		t.Fatalf("before the first run: %s", run)
	}
	asked := taskWallClock(time.Now())
	if _, err := DefaultTaskScheduler().Start(context.Background(), name, 15*time.Second); err != nil {
		t.Fatal(err)
	}
	run := look()
	for deadline := time.Now().Add(10 * time.Second); !run.ended() && time.Now().Before(deadline); run = look() {
		time.Sleep(20 * time.Millisecond)
	}
	if late := run.at.Sub(asked); run.result != 3 || late < 0 || late > 10*time.Second {
		t.Fatalf("run requested at %s: %s", asked, run)
	}
}

func TestTaskProxyMissingTask(t *testing.T) {
	_, err := DefaultTaskScheduler().Query(`\WinUnitdTS1\no-such-task-ts1`)
	if err == nil {
		t.Fatal("missing task must fail Query")
	}
	_, err = DefaultTaskScheduler().Start(context.Background(), `\WinUnitdTS1\no-such-task-ts1`, 5*time.Second)
	if err == nil {
		t.Fatal("missing task must fail Start")
	}
}

func installThrowawayTask(t *testing.T, exe, args string) string {
	t.Helper()
	folder := "WinUnitdTS1"
	name := fmt.Sprintf("wu-ts1-%d-%d", os.Getpid(), time.Now().UnixNano()%1e9)
	full, err := RegisterThrowawayTask(folder, name, exe, args)
	if err != nil {
		t.Skipf("Task Scheduler register %s: %v", full, err)
	}
	t.Cleanup(func() {
		ts := DefaultTaskScheduler()
		_, _ = ts.Stop(context.Background(), full, 10*time.Second)
		if err := DeleteThrowawayTask(folder, name); err != nil {
			t.Errorf("delete throwaway task %s: %v", full, err)
		}
	})
	return full
}
