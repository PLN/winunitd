package manager

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/PLN/winunitd/internal/runtime"
)

// userStopSettle is the time after the stop limit for terminating what is left
// of a user manager, confirming its exit and releasing its profile and desktop.
const userStopSettle = 10 * time.Second

// stopContext bounds how long a caller waits for user managers to stop. A
// caller that gives up earlier does not shorten the time a manager has: the
// worker in h.stops keeps the limit, and a retry joins it.
func (h *UserHost) stopContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, h.cfg.StopLimit+userStopSettle)
}

// askUserManager asks inst's manager to stop, once, and returns the moment at
// which its time is up. That is zero when there is nothing to wait for: it has
// ended, cannot be asked, or comes from a launch that failed or is no longer
// wanted, so that none of its units runs yet. All managers asked during a
// shutdown share one moment.
func (h *UserHost) askUserManager(sid string, inst *userInstance) time.Time {
	h.mu.Lock()
	proc, by := inst.proc, inst.stopBy
	if inst.stopAsked || proc == nil || inst.startedAt.IsZero() {
		h.mu.Unlock()
		return by
	}
	h.mu.Unlock()
	stopper, ok := proc.(runtime.UserManagerStopper)
	if !ok || !proc.Alive() {
		return time.Time{}
	}
	h.mu.Lock()
	if inst.stopAsked { // by the shutdown or by the worker, at the same time
		by = inst.stopBy
		h.mu.Unlock()
		return by
	}
	inst.stopAsked = true
	if inst.stopBy = time.Now().Add(h.cfg.StopLimit); h.closed {
		inst.stopBy = h.stopBy
	}
	by = inst.stopBy
	h.mu.Unlock()
	if err := stopper.RequestStop(); err != nil {
		h.mu.Lock()
		inst.stopBy = time.Time{}
		h.mu.Unlock()
		if !errors.Is(err, runtime.ErrNoStopRequest) {
			h.reportStop(fmt.Sprintf("user manager %s could not be asked to stop: %v; terminated", sid, err))
		}
		return time.Time{}
	}
	return by
}

// endUserManager is the one worker that stops a manager: it asks, waits, and
// terminates what is left. The final Kill also follows a clean exit. It ends
// remaining children, confirms the exit and releases what the launch holds.
func (h *UserHost) endUserManager(sid string, inst *userInstance, proc runtime.UserManagerProc) error {
	late := ""
	if by := h.askUserManager(sid, inst); !by.IsZero() {
		ctx, cancel := context.WithDeadline(context.Background(), by)
		err := proc.Wait(ctx)
		if proc.Alive() {
			late = fmt.Sprintf("user manager %s did not stop within %s", sid, h.cfg.StopLimit)
			if ctx.Err() == nil {
				late = fmt.Sprintf("waiting for user manager %s to stop failed: %v", sid, err)
			}
		}
		cancel()
	}
	err := proc.Kill()
	if err == nil && proc.Alive() {
		err = errors.New("user manager remains alive after termination")
	}
	if late == "" {
		return err
	}
	if err != nil {
		return fmt.Errorf("%s: %w", late, err)
	}
	h.reportStop(late + "; terminated")
	return nil
}

// reportStop records a stop that succeeded only by force. During a shutdown the
// system log can be closed long before a user manager has used its time, so the
// reports are kept for TakeStopReports.
func (h *UserHost) reportStop(reason string) {
	h.cfg.Logf("%s", reason)
	h.mu.Lock()
	closed := h.closed
	if closed {
		h.stopReports = append(h.stopReports, errors.New(reason))
	}
	h.mu.Unlock()
	if !closed && h.cfg.ReportStop != nil {
		h.cfg.ReportStop(reason)
	}
}

// TakeStopReports returns, once, what the shutdown has to record although it
// succeeded: one line for each user manager that did not stop in order.
func (h *UserHost) TakeStopReports() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	reports := h.stopReports
	h.stopReports = nil
	return errors.Join(reports...)
}
