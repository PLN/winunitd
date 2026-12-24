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

// releaseExited releases what the launch of sid's manager still holds when that
// manager has ended, before a new start is tried. Status then shows that it
// waits, and a logon that fails is recorded and delays the next one.
func (h *UserHost) releaseExited(sid string) {
	unlock, free := h.ops.tryLock(sid)
	if !free {
		return
	}
	defer unlock()
	h.mu.Lock()
	inst := h.bySID[sid]
	skip := h.closed || inst == nil || inst.proc == nil || inst.uncertain
	h.mu.Unlock()
	if skip || h.observeRunning(sid) {
		return
	}
	ctx, cancel := context.WithTimeout(h.life, time.Second)
	defer cancel()
	if err := h.cleanupUserInstance(ctx, sid, inst, true); err != nil {
		h.cfg.Logf("release exited user manager %s: %v", sid, err)
	}
}

// Linger has a known SID before native token acquisition. Retain failures in
// the same bounded record budget, without overwriting a concurrent launch.
func (h *UserHost) recordLingerTokenFailure(work *userNativeWork, err error) {
	message := waitFailMessage(err)
	sid := work.sid
	unlock, ok := h.ops.tryLock(sid)
	if !ok {
		return
	}
	defer unlock()
	now := h.cfg.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || work.withdrawn || !h.lingeringLocked(sid) {
		return
	}
	previous := h.bySID[sid]
	if previous == nil && len(h.bySID) >= maxTrackedUserManagers {
		return
	}
	if previous != nil && (previous.proc != nil || previous.err == "") {
		return
	}
	delay := userRecoveryDelay(previous)
	inst := h.newUserInstanceLocked(sid, "", 0, delay, now)
	inst.err = message
	h.bySID[sid] = inst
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
