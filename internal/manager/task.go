package manager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/unit"
)

const defaultTaskStartTimeout = 30 * time.Second

func scheduledTaskName(u *unit.Unit) string {
	if u == nil || u.Service == nil || u.Service.Type != unit.TypeScheduledTask {
		return ""
	}
	return u.Service.TaskName
}

func scheduledTaskUserScopeError() error {
	return fmt.Errorf("Type=scheduled-task is only supported in the system manager")
}

func taskStartTimeout(svc *unit.ServiceSpec) time.Duration {
	if svc != nil && svc.TimeoutStartSecSet && svc.TimeoutStartSec > 0 {
		return svc.TimeoutStartSec
	}
	return defaultTaskStartTimeout
}

func (m *Manager) overlayTask(st *protocol.UnitStatus, taskName string) {
	if st == nil || taskName == "" || m.tasks == nil {
		return
	}
	if st.ActiveState == core.Activating.String() {
		// A start in progress and a restart wait are this manager's own state;
		// the last error is why it retries.
		st.MainPID, st.InvocationID = 0, ""
		return
	}
	got, err := m.tasks.Query(taskName)
	if err != nil {
		st.ActiveState = core.Failed.String()
		st.Error = err.Error()
		st.MainPID = 0
		st.InvocationID = ""
		return
	}
	st.ActiveState = got.ActiveState()
	if got.PID > 0 {
		st.MainPID = got.PID
	} else {
		st.MainPID = 0
	}
	st.InvocationID = ""
}

func (m *Manager) startTask(ctx context.Context, u *unit.Unit) launchResult {
	if m.cfg.UserScope {
		return reportLaunch(scheduledTaskUserScopeError())
	}
	svc := u.Service
	if svc.TaskName == "" {
		return reportLaunch(fmt.Errorf("TaskName is required for Type=scheduled-task"))
	}
	if m.tasks == nil {
		return reportLaunch(fmt.Errorf("Task Scheduler client is not configured"))
	}
	timeout := taskStartTimeout(svc)
	ctx, cancel := m.clockTimeout(ctx, timeout)
	defer cancel()
	st, err := m.tasks.Start(ctx, svc.TaskName, timeout)
	var accepted *runtime.TaskAcceptedError
	switch {
	case errors.As(err, &accepted):
		return reportLaunch(err) // a restart could run the task twice
	case err != nil:
		return reportLaunch(err).retryable()
	case st.ActiveState() == core.Inactive.String():
		return launchResult{completed: true, detail: fmt.Sprintf("the scheduled task ended with result 0x%08X", st.LastResult)}
	}
	return launchResult{}
}

func (m *Manager) stopTask(ctx context.Context, taskName string, timeout time.Duration) error {
	if taskName == "" {
		return nil
	}
	if m.tasks == nil {
		return fmt.Errorf("Task Scheduler client is not configured")
	}
	key := stopKey{nativeKind: "task", nativeName: strings.ToLower(taskName)}
	return m.awaitStop(ctx, key, timeout, func() error {
		_, err := m.tasks.Stop(ctx, taskName, timeout)
		return err
	})
}
