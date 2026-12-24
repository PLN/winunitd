package manager

import (
	"fmt"
	"maps"
	"reflect"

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

// mayRunLocked reports whether sid may have a manager: it has a linger grant, or
// a session, whichever that is, that the policy admits. probed is whether its
// unit files were seen, for a policy that asks for them. Caller holds h.mu.
func (h *UserHost) mayRunLocked(sid string, probed bool) bool {
	if h.lingeringLocked(sid) {
		return true
	}
	if allow, probe := h.admission.decision(sid); !allow && (!probe || !probed) {
		return false
	}
	for _, mapped := range h.sessions {
		if mapped == sid {
			return true
		}
	}
	return false
}

// startWantedLocked reports whether an accepted start may still go on. Events
// that repeat what is known, the periodic pass and policy edits for others do
// not end it. Caller holds h.mu.
func (h *UserHost) startWantedLocked(w *userNativeWork) bool {
	return !w.withdrawn && h.mayRunLocked(w.sid, w.probed)
}

// withdrawStartsLocked ends every start in flight for sid, so that a session or
// grant that comes back meanwhile does not revive one with an old token.
func (h *UserHost) withdrawStartsLocked(sid string) {
	for w := range h.nativeWork {
		if w.sid == sid {
			w.withdrawn = true
		}
	}
}

// withdrawGrantLocked ends what the linger grant of sid held, after that grant
// was removed or replaced: every start that logs on with it, and one for a
// session that has ended since. Caller holds h.mu.
func (h *UserHost) withdrawGrantLocked(sid string) {
	held := h.mayRunLocked(sid, true)
	for w := range h.nativeWork {
		if w.sid == sid && (w.linger || !held) {
			w.withdrawn = true
		}
	}
}

// forgetSessionLocked removes a session that ended or now belongs to another
// user, and withdraws the starts of its user unless something else holds them.
func (h *UserHost) forgetSessionLocked(sessionID uint32) string {
	sid := h.sessions[sessionID]
	delete(h.sessions, sessionID)
	if sid != "" && !h.mayRunLocked(sid, true) {
		h.withdrawStartsLocked(sid)
	}
	return sid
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
		if _, known := h.sessions[id]; !known {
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

func (h *UserHost) acceptSessionIdentity(origin userSessionOrigin, sid string, probed bool, work *userNativeWork) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || !origin.currentLocked(h) {
		return false, nil
	}
	if _, known := h.sessions[origin.session]; !known && len(h.sessions) >= runtime.MaxInteractiveSessions {
		return false, fmt.Errorf("session admission exceeds limit %d", runtime.MaxInteractiveSessions)
	}
	if h.sessions[origin.session] != sid {
		h.forgetSessionLocked(origin.session)
	}
	h.sessions[origin.session] = sid
	work.sid, work.probed, work.launching = sid, probed, ""
	return true, nil
}

func (h *UserHost) recordLogoff(sessionID uint32) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextSessionRequest++ // invalidate an enumeration predating this logoff
	sid := h.forgetSessionLocked(sessionID)
	delete(h.sessionRequests, sessionID)
	delete(h.sessionObservations, sessionID)
	return sid
}

// p is a validated private copy. Revocation effects recheck the latest policy
// after acquiring the SID gate, so an obsolete selection cannot kill a new owner.
func (h *UserHost) acceptAdmissionPolicy(p UserAdmission) ([]string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, fmt.Errorf("user host is closed")
	}
	if !reflect.DeepEqual(p, h.admission) {
		h.admission = p
		h.admissionRevision++
		for id := range h.sessionObservations {
			h.sessionObservations[id] = userSessionObservation{}
		}
	}
	var revoked []string
	for sid := range h.bySID {
		allow, probe := p.decision(sid)
		if !allow && !probe && !h.lingeringLocked(sid) {
			revoked = append(revoked, sid)
		}
	}
	return revoked, nil
}

// Caller owns the SID gate. Returned instance identity remains the cleanup owner.
func (h *UserHost) acceptAdmissionRevocation(sid string) (*userInstance, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	allow, probe := h.admission.decision(sid)
	inst := h.bySID[sid]
	revoke := !allow && !probe && !h.lingeringLocked(sid)
	if revoke {
		for session, mapped := range h.sessions {
			if mapped == sid {
				h.forgetSessionLocked(session)
			}
		}
	}
	return inst, revoke
}

// Caller owns lingerIO and the accepted native work until persistence publication.
// An already accepted mutation must still describe its completed disk effect if
// shutdown began during I/O; closure separately prevents a new launch.
func (h *UserHost) acceptLingerMutation(rec runtime.LingerRecord, enable bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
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
