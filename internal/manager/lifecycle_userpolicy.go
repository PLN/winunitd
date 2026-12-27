package manager

import (
	"errors"
	"fmt"
	"maps"
	"reflect"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
)

// Session observations carry both request identity and accepted policy revision.
// The worker may acquire a token/probe files only outside the decision lock.
type userSessionOrigin struct {
	session           uint32
	request, revision uint64
}

// Caller holds h.mu; this predicate performs no external observation.
func (o userSessionOrigin) currentLocked(h *UserHost) bool {
	return h.sessionRequests[o.session] == o.request && h.admissionRevision == o.revision
}

// mayRunLocked reports whether the account may have a manager at the level. Each
// level has its own grant, and one that lives in a session also needs a sign-in,
// whichever that is. probed is whether the account's unit files were seen, for a
// policy that asks for them. Caller holds h.mu.
func (h *UserHost) mayRunLocked(key userKey, probed bool) bool {
	return h.grantedLocked(key, probed) && (key.level == protocol.LevelBackground || h.signedInLocked(key.sid))
}

func (h *UserHost) grantedLocked(key userKey, probed bool) bool {
	switch key.level {
	case protocol.LevelBackground:
		return h.lingeringLocked(key.sid)
	case protocol.LevelSession:
		allow, probe := h.admission.decision(key.sid)
		return allow || probe && probed
	case protocol.LevelSessionAdmin:
		return h.cfg.Levels != nil && h.cfg.Levels.AllowsSessionAdmin(key.sid)
	}
	return false
}

// mayKeepLocked reports whether an instance may stay: its level is still granted,
// and the sign-in it borrows, if any, has not ended. Caller holds h.mu.
func (h *UserHost) mayKeepLocked(inst *userInstance) bool {
	return h.mayRunLocked(inst.key, true) && (inst.lender == nil || h.sessions[inst.lender.session] == inst.lender)
}

// signedInLocked reports whether the account is signed in to any session.
func (h *UserHost) signedInLocked(sid string) bool {
	for _, signIn := range h.sessions {
		if signIn.sid == sid {
			return true
		}
	}
	return false
}

// startWantedLocked reports whether an accepted start may still go on. Events
// that repeat what is known, the periodic pass and policy edits for others do
// not end it. Caller holds h.mu.
func (h *UserHost) startWantedLocked(start *userStart) bool {
	return !start.withdrawn && h.mayRunLocked(start.key, start.probed) &&
		(start.signIn == nil || h.sessions[start.signIn.session] == start.signIn)
}

// withdrawStartsLocked ends every start in flight that has lost its grant or its
// sign-in, so that one that comes back does not revive it with an old token.
func (h *UserHost) withdrawStartsLocked() {
	for w := range h.nativeWork {
		if w.start != nil && !h.startWantedLocked(w.start) {
			w.start.withdrawn = true
		}
	}
}

// withdrawGrantLocked ends the starts that log on with the linger grant of sid,
// after that grant was removed or replaced. Caller holds h.mu.
func (h *UserHost) withdrawGrantLocked(sid string) {
	for w := range h.nativeWork {
		if w.start != nil && w.start.key == (userKey{sid, protocol.LevelBackground}) {
			w.start.withdrawn = true
		}
	}
}

// endSignInLocked removes the sign-in to a session, and the starts that used it.
// It returns the account that was signed in.
func (h *UserHost) endSignInLocked(sessionID uint32) string {
	signIn := h.sessions[sessionID]
	if signIn == nil {
		return ""
	}
	delete(h.sessions, sessionID)
	h.withdrawStartsLocked()
	h.levelsChangedLocked()
	return signIn.sid
}

func (h *UserHost) acceptSessionRequest(sessionID uint32) (uint64, *userNativeWork, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return 0, nil, nil
	}
	if _, known := h.sessionObservations[sessionID]; !known && len(h.sessionObservations) >= runtime.MaxInteractiveSessions {
		return 0, nil, fmt.Errorf("observed session admission exceeds limit %d", runtime.MaxInteractiveSessions)
	}
	if _, known := h.sessions[sessionID]; !known && len(h.sessions) >= runtime.MaxInteractiveSessions {
		return 0, nil, fmt.Errorf("session admission exceeds limit %d", runtime.MaxInteractiveSessions)
	}
	if _, known := h.sessionRequests[sessionID]; !known && len(h.sessionRequests) >= runtime.MaxInteractiveSessions {
		return 0, nil, fmt.Errorf("pending session admission exceeds limit %d", runtime.MaxInteractiveSessions)
	}
	h.nextSessionRequest++
	request := h.nextSessionRequest
	work, err := h.acceptNativeUserWorkLocked()
	if err != nil { // one already in progress for this session goes on
		return 0, nil, fmt.Errorf("session %d admission: %w", sessionID, err)
	}
	h.sessionRequests[sessionID] = request
	if _, known := h.sessionObservations[sessionID]; !known {
		h.sessionObservations[sessionID] = userSessionObservation{}
	}
	return request, work, nil
}

// sessionUserUnknownLocked reports whether a lookup is in progress for a session
// that has no user yet. Caller holds h.mu.
func (h *UserHost) sessionUserUnknownLocked() bool {
	for id := range h.sessionRequests {
		if h.sessions[id] == nil {
			return true
		}
	}
	return false
}

func (h *UserHost) finishSessionRequest(sessionID uint32, request uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessionRequests[sessionID] == request {
		delete(h.sessionRequests, sessionID)
	}
}

// acceptSignIn records who is signed in to a session, whatever is granted to that
// account: a borrowed logon and the state of its levels depend on it too. It
// returns nil for a lookup that a later event replaced. fresh is whether the host
// did not know this sign-in yet.
func (h *UserHost) acceptSignIn(origin userSessionOrigin, sid string) (signIn *userSignIn, fresh bool, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.sessionRequests[origin.session] != origin.request {
		return nil, false, nil
	}
	if known := h.sessions[origin.session]; known != nil {
		if known.sid == sid {
			return known, false, nil
		}
		h.endSignInLocked(origin.session) // the next pass stops what it held
	} else if len(h.sessions) >= runtime.MaxInteractiveSessions {
		return nil, false, fmt.Errorf("session admission exceeds limit %d", runtime.MaxInteractiveSessions)
	}
	signIn = &userSignIn{session: origin.session, sid: sid}
	h.sessions[origin.session] = signIn
	h.levelsChangedLocked()
	return signIn, true, nil
}

var (
	errStartUnwanted   = errors.New("user manager launch is no longer requested")
	errStartInProgress = errors.New("another start of this user manager is in progress")
	errStartDelayed    = errors.New("user manager recovery is delayed")
	errStartOwned      = errors.New("the previous user manager has not been cleaned up yet")
)

// acceptStartLocked makes work the one start of a manager. launching names the
// native call that follows at once, if any. Caller holds h.mu.
func (h *UserHost) acceptStartLocked(work *userNativeWork, start *userStart, launching string) error {
	inst := h.managers[start.key]
	switch {
	case h.closed:
		return fmt.Errorf("user host is shutting down or closed")
	case !h.startWantedLocked(start):
		return errStartUnwanted
	case h.startingLocked(start.key):
		return errStartInProgress
	case inst != nil && inst.proc == nil && h.cfg.Now().Before(inst.nextStart):
		return errStartDelayed
	case inst != nil && inst.proc != nil && start.key.level != protocol.LevelSession:
		// No logon for a manager that cannot start. A session start has its token
		// already, and its launch looks at the previous process itself.
		return errStartOwned
	}
	work.start, work.launching = start, launching
	return nil
}

func (h *UserHost) acceptStart(work *userNativeWork, start *userStart, launching string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.acceptStartLocked(work, start, launching)
}

// recordLogoff ends the sign-in to a session and returns the account it was of.
func (h *UserHost) recordLogoff(sessionID uint32) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextSessionRequest++ // invalidate an enumeration predating this logoff
	sid := h.endSignInLocked(sessionID)
	delete(h.sessionRequests, sessionID)
	delete(h.sessionObservations, sessionID)
	return sid
}

// p is a validated private copy. Revocation effects recheck the latest policy
// after acquiring the manager's gate, so an obsolete selection cannot kill a new
// owner.
func (h *UserHost) acceptAdmissionPolicy(p UserAdmission) ([]userKey, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.levelsChangedLocked()
	if h.closed {
		return nil, fmt.Errorf("user host is closed")
	}
	if !reflect.DeepEqual(p, h.admission) {
		h.admission = p
		h.admissionRevision++
		for id := range h.sessionObservations {
			h.sessionObservations[id] = userSessionObservation{}
		}
		h.withdrawStartsLocked()
	}
	var revoked []userKey
	for key := range h.managers {
		if h.admissionRevokedLocked(key) {
			revoked = append(revoked, key)
		}
	}
	return revoked, nil
}

// admissionRevokedLocked reports whether the policy no longer allows a session
// manager. One that was admitted for its unit files stays when they go.
func (h *UserHost) admissionRevokedLocked(key userKey) bool {
	allow, probe := h.admission.decision(key.sid)
	return key.level == protocol.LevelSession && !allow && !probe
}

// Caller owns the manager's gate. Returned instance identity remains the cleanup
// owner.
func (h *UserHost) acceptAdmissionRevocation(key userKey) (*userInstance, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.managers[key], h.admissionRevokedLocked(key)
}

// Caller owns lingerIO and the accepted native work until persistence publication.
// An already accepted mutation must still describe its completed disk effect if
// shutdown began during I/O; closure separately prevents a new launch.
func (h *UserHost) acceptLingerMutation(rec runtime.LingerRecord, enable bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.levelsChangedLocked()
	h.lingerRevision++
	known, present := h.lingerRecords[rec.SID]
	if enable {
		h.lingerRecords[rec.SID] = rec
	} else {
		delete(h.lingerRecords, rec.SID)
	}
	if present && (!enable || known != rec) {
		h.withdrawGrantLocked(rec.SID)
	}
}

// Caller owns lingerIO. accepted is a private validated map transferred into
// policy ownership. Rendering observation errors and all I/O precede this handler.
func (h *UserHost) acceptLingerSnapshot(accepted map[string]runtime.LingerRecord, scanError string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.levelsChangedLocked()
	var removed []string
	if !h.closed {
		previous := h.lingerRecords
		h.lingerRecords = accepted
		for sid, known := range previous {
			rec, present := accepted[sid]
			if !present {
				removed = append(removed, sid)
			}
			if !present || rec != known {
				h.withdrawGrantLocked(sid)
			}
		}
		if !maps.Equal(previous, accepted) {
			h.lingerRevision++
		}
		h.lingerKnown = true
		h.lingerError = scanError
	}
	return removed
}
