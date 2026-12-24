package manager

import (
	"context"
	"fmt"

	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/unit"
)

// earlyExitError is a main process that ended before it was ready. The launch
// adds the exit code once the process is confirmed gone.
type earlyExitError struct{ awaited string }

func (e *earlyExitError) Error() string { return "main process exited before " + e.awaited }

// The launch operation owns the shared creation/readiness budget and process.
// Probes run serially outside the decision mutex and cannot publish lifecycle.
func (m *Manager) waitProbeReadiness(ctx context.Context, owner runtimeIdentity, proc runtime.Process, svc *unit.ServiceSpec) error {
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("startup readiness canceled or timed out: %w", err)
		}
		m.mu.Lock()
		current := owner.currentLocked(m) && !m.closed && !owner.record.stopping && owner.record.proc == proc
		m.mu.Unlock()
		if !current {
			return fmt.Errorf("startup readiness superseded")
		}
		if !proc.Alive() {
			return &earlyExitError{awaited: string(svc.ReadinessMode) + " readiness"}
		}
		probeCtx, cancel := context.WithTimeout(ctx, svc.ReadinessTimeoutSec)
		err := svc.ProbeReadiness(probeCtx)
		if err == nil {
			err = probeCtx.Err()
		}
		cancel()
		if err == nil && ctx.Err() == nil && proc.Alive() {
			return nil
		}
		if !proc.Alive() {
			return &earlyExitError{awaited: string(svc.ReadinessMode) + " readiness"}
		}
		timer := m.clock().Timer(svc.ReadinessIntervalSec)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("startup readiness canceled or timed out: %w", ctx.Err())
		case <-timer.C():
			timer.Stop()
		}
	}
}
