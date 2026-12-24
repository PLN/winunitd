package manager

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/unit"
)

const defaultSCMStartTimeout = 30 * time.Second

func scmServiceName(u *unit.Unit) string {
	if u == nil || u.Service == nil || u.Service.Type != unit.TypeSCM {
		return ""
	}
	return u.Service.ServiceName
}

func scmUserScopeError() error {
	return fmt.Errorf("Type=scm is only supported in the system manager")
}

func scmStartTimeout(svc *unit.ServiceSpec) time.Duration {
	if svc != nil && svc.TimeoutStartSecSet && svc.TimeoutStartSec > 0 {
		return svc.TimeoutStartSec
	}
	return defaultSCMStartTimeout
}

func (m *Manager) overlaySCM(st *protocol.UnitStatus, serviceName string) {
	if st == nil || serviceName == "" || m.scm == nil {
		return
	}
	if st.ActiveState == core.Activating.String() {
		// A start in progress and a restart wait are this manager's own state;
		// the last error is why it retries.
		st.MainPID, st.InvocationID = 0, ""
		return
	}
	got, err := m.scm.Query(serviceName)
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

func (m *Manager) startSCM(ctx context.Context, u *unit.Unit) launchResult {
	if m.cfg.UserScope {
		return reportLaunch(scmUserScopeError())
	}
	svc := u.Service
	if svc.ServiceName == "" {
		return reportLaunch(fmt.Errorf("ServiceName is required for Type=scm"))
	}
	if m.scm == nil {
		return reportLaunch(fmt.Errorf("SCM client is not configured"))
	}
	timeout := scmStartTimeout(svc)
	ctx, cancel := m.clockTimeout(ctx, timeout)
	defer cancel()
	if _, err := m.scm.Start(ctx, svc.ServiceName, timeout); err != nil {
		return reportLaunch(err).retryable()
	}
	return launchResult{}
}

func (m *Manager) stopSCM(ctx context.Context, serviceName string, timeout time.Duration) error {
	if serviceName == "" {
		return nil
	}
	if m.scm == nil {
		return fmt.Errorf("SCM client is not configured")
	}
	key := stopKey{nativeKind: "scm", nativeName: strings.ToLower(serviceName)}
	return m.awaitStop(ctx, key, timeout, func() error {
		_, err := m.scm.Stop(ctx, serviceName, timeout)
		return err
	})
}
