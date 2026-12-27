package manager

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
)

// A session-admin manager runs in the account's session on the full token that
// Windows keeps beside the limited one. It has a start of its own, not that of
// the session manager: either may be allowed without the other.

func sessionAdminKey(sid string) userKey { return userKey{sid, protocol.LevelSessionAdmin} }

// startSessionAdmins starts the session-admin managers that do not run, for a
// periodic pass.
func (h *UserHost) startSessionAdmins() {
	h.mu.Lock()
	chosen := make(map[string]*userSignIn) // the lowest session of each account
	for _, id := range slices.Sorted(maps.Keys(h.sessions)) {
		signIn := h.sessions[id]
		if chosen[signIn.sid] == nil && h.sessionAdminDueLocked(signIn) {
			chosen[signIn.sid] = signIn
		}
	}
	h.mu.Unlock()
	due := slices.DeleteFunc(slices.Collect(maps.Values(chosen)), func(signIn *userSignIn) bool {
		return h.observeRunning(sessionAdminKey(signIn.sid))
	})
	h.dispatchNativeUserWork(len(due), func(i int, work *userNativeWork, done func()) {
		go func() {
			defer done()
			h.startSessionAdminAccepted(due[i], work)
		}()
	})
}

func (h *UserHost) sessionAdminDueLocked(signIn *userSignIn) bool {
	key := sessionAdminKey(signIn.sid)
	return h.cfg.FullToken != nil && !signIn.noFullRights && h.mayRunLocked(key, true) && !h.startingLocked(key)
}

// startSessionAdmin starts the session-admin manager for one new sign-in.
func (h *UserHost) startSessionAdmin(signIn *userSignIn) {
	h.mu.Lock()
	due := h.sessionAdminDueLocked(signIn)
	h.mu.Unlock()
	if !due || h.observeRunning(sessionAdminKey(signIn.sid)) {
		return
	}
	if work, err := h.acceptNativeUserWork(); err == nil {
		h.startSessionAdminAccepted(signIn, work)
	}
}

func (h *UserHost) startSessionAdminAccepted(signIn *userSignIn, work *userNativeWork) {
	var tok *runtime.UserToken
	defer func() {
		if err := h.finishNativeUserWork(work, tok); err != nil {
			h.cfg.Logf("session %d token cleanup: %v", signIn.session, err)
		}
	}()
	start := &userStart{key: sessionAdminKey(signIn.sid), signIn: signIn}
	h.releaseExited(start.key)
	if err := h.acceptStart(work, start, "user manager "+start.key.String()); err != nil {
		if !quietStartError(err) {
			h.cfg.Logf("start user manager %s: %v", start.key, err)
		}
		return
	}
	var err error
	tok, err = h.cfg.FullToken(signIn.session, signIn.sid)
	h.setLaunching(work, "")
	if err == nil && tok == nil {
		err = errors.New("full token is unavailable")
	}
	switch {
	case errors.Is(err, runtime.ErrNoFullRights):
		// Not a failure to repeat: only a new sign-in or policy changes it.
		h.mu.Lock()
		signIn.noFullRights = true
		h.levelsChangedLocked()
		h.mu.Unlock()
	case errors.Is(err, runtime.ErrNoSessionUser):
		h.mu.Lock()
		if h.sessions[signIn.session] == signIn {
			h.endSignInLocked(signIn.session)
		}
		h.mu.Unlock()
	case err != nil:
		err = fmt.Errorf("session %d: %w", signIn.session, err)
		h.recordTokenFailure(start, err)
	default:
		err = h.ensureRunning(work, tok)
	}
	if err != nil {
		h.cfg.Logf("start user manager %s: %v", start.key, err)
		return
	}
	h.cfg.Logf("user manager %s started (session %d)", start.key, signIn.session)
}

// quietStartError reports an outcome that every pass can have while all is well.
func quietStartError(err error) bool {
	return errors.Is(err, errStartUnwanted) || errors.Is(err, errStartInProgress) || errors.Is(err, errStartDelayed) || errors.Is(err, errStartOwned)
}

// refreshUserLevels reads user-levels.json again.
func (h *UserHost) refreshUserLevels() {
	if h.cfg.Levels == nil {
		return
	}
	before := h.cfg.Levels.LastError()
	changed, err := h.cfg.Levels.Refresh()
	if err != nil && h.cfg.Levels.LastError() != before {
		h.cfg.Logf("user levels policy: %v", err)
	}
	if changed {
		h.acceptUserLevels()
	}
}

// acceptUserLevels follows a change of the policy. An account that lost
// session-admin gets the normal stop of its manager; accounts without full rights
// are tried once more by the next pass.
func (h *UserHost) acceptUserLevels() {
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.levelsChangedLocked()
	for _, signIn := range h.sessions {
		signIn.noFullRights = false
	}
	h.withdrawStartsLocked()
	for key := range h.managers {
		if key.level == protocol.LevelSessionAdmin && !h.mayRunLocked(key, true) {
			h.queueIdleCleanupLocked(key)
		}
	}
}
