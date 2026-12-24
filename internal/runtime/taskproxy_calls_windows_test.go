//go:build windows

package runtime

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// scriptedTask stands for a registered task; the COM thread and the deadlines
// around it are the real ones.
type scriptedTask struct {
	mu          sync.Mutex
	state       TaskState
	last        taskRun
	lastErr     error
	looks       int
	runs, stops int
	onRun       func(*scriptedTask)
	onLook      func(*scriptedTask)
}

func (s *scriptedTask) status() (TaskStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.looks++
	if s.onLook != nil {
		s.onLook(s)
	}
	return TaskStatus{State: s.state}, nil
}

func (s *scriptedTask) lastRun() (taskRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last, s.lastErr
}

func (s *scriptedTask) Run() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs++
	if s.onRun != nil {
		s.onRun(s)
	}
	return nil
}

func (s *scriptedTask) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stops++
	s.state = TaskReady
	return nil
}

func (s *scriptedTask) calls() (runs, stops int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runs, s.stops
}

func scriptedTasks(tasks map[string]*scriptedTask) winTasks {
	return winTasks{open: func(ctx context.Context, name string, fn func(taskObject) error) error {
		return onTaskThread(ctx, func() error { return fn(tasks[name]) })
	}}
}

// A task can end between two looks. The time and the result of its last run then
// tell what became of the request, as measured on Windows 11.
func TestTaskStartNotSeenRunning(t *testing.T) {
	earlier := taskRun{at: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	never := taskRun{at: time.Date(1999, 11, 30, 0, 0, 0, 0, time.UTC), result: schedSTaskHasNotRun}
	ends := func(result uint32) func(*scriptedTask) {
		return func(s *scriptedTask) { s.last = taskRun{at: taskWallClock(time.Now()), result: result} }
	}
	for name, tc := range map[string]struct {
		state  TaskState
		last   taskRun
		onRun  func(*scriptedTask)
		onLook func(*scriptedTask)
		runs   int
		result uint32
		err    string
	}{
		"ended":              {last: never, onRun: ends(0), runs: 1},
		"ended with 3":       {last: earlier, onRun: ends(3), runs: 1, result: 3},
		"program is missing": {last: never, onRun: ends(0x80070002), runs: 1, err: "cannot find the file specified. (0x80070002)"},
		"account is not signed in": {last: never, runs: 1,
			err: "accepted the run but was not seen running (ready; it has never run)"},
		"earlier run only": {last: earlier, runs: 1,
			err: "accepted the run but was not seen running (ready; last run 2026-01-02 03:04:05, result 0x00000000)"},
		"queued by its trigger": {state: TaskQueued, last: earlier, onLook: func(s *scriptedTask) {
			if s.looks == 2 {
				s.state = TaskReady
				ends(0)(s)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			task := &scriptedTask{state: TaskReady, last: tc.last, onRun: tc.onRun, onLook: tc.onLook}
			if tc.state != 0 {
				task.state = tc.state
			}
			st, err := scriptedTasks(map[string]*scriptedTask{"job": task}).Start(context.Background(), "job", 500*time.Millisecond)
			if runs, _ := task.calls(); runs != tc.runs {
				t.Fatalf("Run was called %d times", runs)
			}
			if tc.err == "" {
				if err != nil || st.ActiveState() != "inactive" || st.LastResult != tc.result {
					t.Fatalf("start = %+v, %v", st, err)
				}
				return
			}
			var accepted *TaskAcceptedError
			if err == nil || !errors.As(err, &accepted) || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("start = %+v, %v", st, err)
			}
		})
	}
}

// A task that Windows shows as running or queued is known to have been taken,
// also when its history cannot be read.
func TestTaskStartWithoutHistory(t *testing.T) {
	unreadable := errors.New("history cannot be read")
	started := &scriptedTask{state: TaskReady, onRun: func(s *scriptedTask) { s.state, s.lastErr = TaskRunning, unreadable }}
	queued := &scriptedTask{state: TaskQueued, lastErr: unreadable}
	tasks := scriptedTasks(map[string]*scriptedTask{"started": started, "queued": queued})
	if st, err := tasks.Start(context.Background(), "started", time.Second); err != nil || st.ActiveState() != "active" {
		t.Errorf("task seen running: %+v, %v", st, err)
	}
	var accepted *TaskAcceptedError
	if _, err := tasks.Start(context.Background(), "queued", time.Second); !errors.As(err, &accepted) || !errors.Is(err, unreadable) {
		t.Errorf("queued task: %v", err)
	}
}

// LastRunTime counts whole seconds, so a second run can leave it as it was.
func TestTaskStartTwiceInOneSecond(t *testing.T) {
	now := time.Now()
	time.Sleep(now.Truncate(time.Second).Add(time.Second).Sub(now)) // both runs fit in this second
	task := &scriptedTask{state: TaskReady, last: taskRun{at: taskWallClock(time.Now())}}
	st, err := scriptedTasks(map[string]*scriptedTask{"job": task}).Start(context.Background(), "job", 500*time.Millisecond)
	if err != nil || st.ActiveState() != "inactive" {
		t.Fatalf("start = %+v, %v", st, err)
	}
}

func TestTaskRequestsExpireWhileQueued(t *testing.T) {
	task := &scriptedTask{state: TaskReady}
	running := &scriptedTask{state: TaskRunning}
	tasks := scriptedTasks(map[string]*scriptedTask{"idle": task, "running": running})
	entered, release := make(chan struct{}), make(chan struct{})
	go onTaskThread(context.Background(), func() error { close(entered); <-release; return nil })
	<-entered
	free := time.AfterFunc(5*time.Second, func() { close(release) }) // for a request that waits for the thread
	defer free.Stop()

	begin := time.Now()
	_, startErr := tasks.Start(context.Background(), "idle", 40*time.Millisecond)
	_, stopErr := tasks.Stop(context.Background(), "running", 40*time.Millisecond)
	if waited := time.Since(begin); waited > 3*time.Second {
		t.Errorf("requests waited %s for the thread", waited)
	}
	for _, err := range []error{startErr, stopErr} {
		var accepted *TaskAcceptedError
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "Task Scheduler is busy") || errors.As(err, &accepted) {
			t.Errorf("expired request: %v", err)
		}
	}
	if free.Stop() {
		close(release)
	}
	if err := onTaskThread(context.Background(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	runs, _ := task.calls()
	if _, stops := running.calls(); runs != 0 || stops != 0 {
		t.Fatalf("expired requests were executed: %d runs, %d stops", runs, stops)
	}
}

func TestTaskWaitLeavesTurnsToOthers(t *testing.T) {
	slow := &scriptedTask{state: TaskReady, onRun: func(s *scriptedTask) { s.state = TaskQueued }}
	other := &scriptedTask{state: TaskRunning}
	tasks := scriptedTasks(map[string]*scriptedTask{"slow": slow, "other": other})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := tasks.Start(ctx, "slow", 30*time.Second); done <- err }()
	for runs := 0; runs == 0; runs, _ = slow.calls() {
		time.Sleep(time.Millisecond)
	}
	if st, err := tasks.Query("other"); err != nil || st.ActiveState() != "active" {
		t.Fatalf("query beside a start that waits: %+v, %v", st, err)
	}
	select {
	case err := <-done:
		t.Fatalf("start ended: %v", err)
	default:
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled start: %v", err)
	}
}
