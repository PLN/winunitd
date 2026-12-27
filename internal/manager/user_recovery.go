package manager

import (
	"context"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
)

// RecoveryStatus copies decisions without querying native process handles.
// Records share the tracked-instance cap and are removed by explicit cleanup.
func (h *UserHost) RecoveryStatus() []protocol.UserRecoveryStatus {
	return h.decisionSnapshot().recovery
}

// releaseExited releases what the launch of a manager still holds when that
// manager has ended, before a new start is tried. Status then shows that it
// waits, and a logon that fails is recorded and delays the next one.
func (h *UserHost) releaseExited(key userKey) {
	unlock, free := h.ops.tryLock(key.String())
	if !free {
		return
	}
	defer unlock()
	h.mu.Lock()
	inst := h.managers[key]
	skip := h.closed || inst == nil || inst.proc == nil || inst.uncertain
	h.mu.Unlock()
	if skip || h.observeRunning(key) {
		return
	}
	ctx, cancel := context.WithTimeout(h.life, time.Second)
	defer cancel()
	if err := h.cleanupUserInstance(ctx, inst, true); err != nil {
		h.cfg.Logf("release exited user manager %s: %v", key, err)
	}
}

// recordTokenFailure keeps a start that got no token as a waiting instance,
// without overwriting a concurrent launch. Its account is known, so it shares
// the bounded record budget.
func (h *UserHost) recordTokenFailure(start *userStart, err error) {
	message := waitFailMessage(err)
	unlock, ok := h.ops.tryLock(start.key.String())
	if !ok {
		return
	}
	defer unlock()
	now := h.cfg.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.levelsChangedLocked()
	previous := h.managers[start.key]
	if h.closed || !h.startWantedLocked(start) || !h.roomLocked(start.key.sid) {
		return
	}
	if previous != nil && (previous.proc != nil || previous.err == "") {
		return
	}
	inst := h.newUserInstanceLocked(start.key, userRecoveryDelay(previous), now)
	inst.err, inst.code = message, protocol.LevelCodeLogonFailed
	h.managers[start.key] = inst
}

// userRecoveryDelay resets after confirmed stable running time: from launch
// to the last liveness check that saw the same process. Waiting after an exit,
// and the unobserved time before it, never count (#254).
func userRecoveryDelay(previous *userInstance) time.Duration {
	if previous == nil || (!previous.startedAt.IsZero() && previous.aliveAt.Sub(previous.startedAt) >= userRecoveryStableTime) {
		return userRecoveryMinDelay
	}
	delay := previous.restartDelay * 2
	if delay < userRecoveryMinDelay {
		return userRecoveryMinDelay
	}
	if delay > userRecoveryMaxDelay {
		return userRecoveryMaxDelay
	}
	return delay
}
