package manager

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
)

// Counts accounts, each with a manager for up to every level. Includes failed
// launch/stop ownership, so uncertainty cannot open capacity for another process
// while the previous native resources remain retained.
const maxTrackedUserAccounts = 128

const (
	userRecoveryMinDelay   = time.Second
	userRecoveryMaxDelay   = time.Minute
	userRecoveryStableTime = time.Minute
)

// acceptUserSessions publishes one authoritative enumeration. Reserving logon
// requests in the same decision prevents a later logoff from being overwritten
// when the enumeration worker eventually reaches that session's token lookup.
func (h *UserHost) acceptUserSessions(ids []uint32, epoch, revision uint64) (map[uint32]uint64, []userKey) {
	if len(ids) > runtime.MaxInteractiveSessions {
		return nil, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.nextSessionRequest != epoch || h.admissionRevision != revision {
		return nil, nil
	}
	h.nextSessionRequest++ // even an empty snapshot supersedes older enumerations
	requests := make(map[uint32]uint64, len(ids))
	present := make(map[uint32]bool, len(ids))
	for _, id := range ids {
		if present[id] {
			continue
		}
		present[id] = true
		// A lookup or start in progress goes on, however long it hangs. Asking
		// again would only take another of the few places.
		if _, asked := h.sessionRequests[id]; asked {
			continue
		}
		if known := h.sessions[id]; known != nil && h.startingLocked(userKey{known.sid, protocol.LevelSession}) {
			continue
		}
		h.nextSessionRequest++
		requests[id] = h.nextSessionRequest
		h.sessionRequests[id] = h.nextSessionRequest
	}
	for id := range h.sessions {
		if !present[id] {
			h.endSignInLocked(id)
		}
	}
	for id := range h.sessionRequests {
		if !present[id] {
			delete(h.sessionRequests, id)
		}
	}
	for id := range h.sessionObservations {
		if !present[id] {
			delete(h.sessionObservations, id)
		}
	}
	for id := range present {
		if _, known := h.sessionObservations[id]; !known {
			h.sessionObservations[id] = userSessionObservation{}
		}
	}
	// Include retained failed cleanup so a later pass retries it even though
	// the original session mapping was already removed.
	return requests, slices.Collect(maps.Keys(h.managers))
}

// roomLocked reports whether the account may have one more manager. An account
// that is tracked already may have one at each level.
func (h *UserHost) roomLocked(sid string) bool {
	accounts := make(map[string]struct{})
	for key := range h.managers {
		if key.sid == sid {
			return true
		}
		accounts[key.sid] = struct{}{}
	}
	return len(accounts) < maxTrackedUserAccounts
}

func errNoRoom() error {
	return fmt.Errorf("tracked user account limit %d: %w", maxTrackedUserAccounts, protocol.ErrBusy())
}

// User-host instance decisions use h.mu and retained instance identity. The
// manager's gate serializes workers; token lookup, liveness, launch and kill stay
// outside these decisions. Session/admission/linger policy uses
// lifecycle_userpolicy.go.
func (h *UserHost) inspectUserLaunch(start *userStart) (*userInstance, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || !h.startWantedLocked(start) {
		return nil, errStartUnwanted
	}
	inst := h.managers[start.key]
	if !h.roomLocked(start.key.sid) {
		return nil, errNoRoom()
	}
	if inst != nil && inst.uncertain {
		return nil, fmt.Errorf("user manager termination is unconfirmed; retry cleanup")
	}
	return inst, nil
}

func (h *UserHost) acceptUserLaunch(start *userStart, logon userLogon) (*userInstance, error) {
	now := h.cfg.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.levelsChangedLocked()
	if h.closed || !h.startWantedLocked(start) {
		return nil, errStartUnwanted
	}
	if h.cfg.AdmissionHold != "" {
		return nil, fmt.Errorf("user-manager admission is held: %s", h.cfg.AdmissionHold)
	}
	if !h.roomLocked(start.key.sid) {
		return nil, errNoRoom()
	}
	previous := h.managers[start.key]
	if previous != nil {
		if now.Before(previous.nextStart) {
			return nil, fmt.Errorf("user manager recovery delayed until %s", previous.nextStart.Format(time.RFC3339Nano))
		}
	}
	inst := h.newUserInstanceLocked(start.key, userRecoveryDelay(previous), now)
	inst.userLogon, inst.launching = logon, true
	if start.key.level == protocol.LevelBackground {
		inst.lender = start.signIn
	}
	h.managers[start.key] = inst // shutdown retains accepted work even before process creation
	return inst, nil
}

// applyUserLaunch adopts what the launcher returned. It reports whether the
// manager is no longer wanted: its grant or sign-in ended during the launch.
func (h *UserHost) applyUserLaunch(start *userStart, inst *userInstance, proc runtime.UserManagerProc, err error) bool {
	message := waitFailMessage(err)
	pid := 0
	if proc != nil {
		pid = proc.PID()
	}
	now := h.cfg.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.levelsChangedLocked()
	inst.proc = proc // even a failed or superseded creation remains owned
	inst.pid = pid
	inst.launching = false
	superseded := h.closed || h.managers[inst.key] != inst || !h.startWantedLocked(start)
	inst.nextStart = now.Add(inst.restartDelay)
	if err != nil {
		inst.err, inst.code = message, launchCode(err)
		if errors.Is(err, errStateNotWritten) {
			// Tried again at the next check, and no reason to wait longer after
			// the next real failure.
			inst.nextStart = now
			inst.restartDelay /= 2
		}
	}
	if proc == nil {
		if h.managers[inst.key] == inst && superseded {
			delete(h.managers, inst.key)
		}
		if err == nil {
			inst.err, inst.code = "user manager launcher returned no process", protocol.LevelCodeLaunchFailed
		}
	} else if err != nil {
		inst.uncertain = true
	} else if !superseded {
		inst.startedAt = now
		inst.ready = h.cfg.Answers == nil
	}
	return superseded
}

func launchCode(err error) string {
	var refused *runtime.StoreRefusedError
	if errors.As(err, &refused) {
		return protocol.LevelCodeStoreRefused
	}
	return protocol.LevelCodeLaunchFailed
}

// observeUserAlive records a liveness check that saw proc running. sampled is
// taken before the check, so a slow positive result never credits time after
// the process exited. A stale observation of a replaced instance or process is
// ignored.
func (h *UserHost) observeUserAlive(inst *userInstance, proc runtime.UserManagerProc, sampled time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.managers[inst.key] != inst || inst.proc != proc || inst.startedAt.IsZero() || sampled.Before(inst.startedAt) {
		return
	}
	if sampled.After(inst.aliveAt) {
		inst.aliveAt = sampled
	}
}

func (h *UserHost) acceptUserCleanup(inst *userInstance) runtime.UserManagerProc {
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.levelsChangedLocked()
	inst.uncertain = true
	if inst.stopDue.IsZero() {
		inst.stopDue = time.Now().Add(h.cfg.StopLimit + userStopSettle)
	}
	return inst.proc
}

func (h *UserHost) applyUserCleanup(inst *userInstance, err error, retainRecovery bool) {
	message := waitFailMessage(err)
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.levelsChangedLocked()
	if h.managers[inst.key] != inst {
		return
	}
	if err == nil {
		if retainRecovery && !h.closed {
			inst.proc = nil
			inst.pid = 0
			inst.uncertain = false
			inst.err, inst.code = "user manager exited; awaiting recovery", protocol.LevelCodeCrashed
		} else {
			delete(h.managers, inst.key)
		}
	} else {
		inst.err = message
	}
}

func (h *UserHost) acceptUserShutdown() map[userKey]*userInstance {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sealShutdownLocked()
	return maps.Clone(h.managers)
}

// Caller holds h.mu. No token, profile, filesystem or process work occurs here.
func (h *UserHost) sealShutdownLocked() {
	if !h.closed {
		h.closed = true
		h.stopBy = time.Now().Add(h.cfg.StopLimit)
		h.endLife()
	}
	if d := h.idleDispatch; d != nil {
		d.cancel()
		select {
		case d.wake <- struct{}{}:
		default:
		}
	}
	h.sessions = make(map[uint32]*userSignIn)
	h.sessionRequests = make(map[uint32]uint64)
	h.sessionObservations = make(map[uint32]userSessionObservation)
	h.levelsChangedLocked()
}

// Caller holds h.mu. Even pre-launch token failures receive a distinct attempt ID.
func (h *UserHost) newUserInstanceLocked(key userKey, delay time.Duration, now time.Time) *userInstance {
	h.instanceSequence++
	return &userInstance{id: fmt.Sprintf("%s-%d", h.hostID, h.instanceSequence), key: key, admissionRevision: h.admissionRevision, lingerRevision: h.lingerRevision, restartDelay: delay, nextStart: now.Add(delay)}
}
