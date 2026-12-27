package manager

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/PLN/winunitd/internal/protocol"
)

// The state of every account and level follows from what the host knows. It is
// worked out when somebody asks, so it cannot differ from what the host does.

// levelStatusLocked is the state of one level, also without an instance. An
// instance keeps its ID here until everything it started is confirmed to have
// ended. Caller holds h.mu.
func (h *UserHost) levelStatusLocked(key userKey) protocol.LevelStatus {
	inst := h.managers[key]
	if inst != nil && (inst.proc != nil || inst.launching) {
		s := protocol.LevelStatus{State: protocol.LevelStateStarting, InstanceID: inst.id, PID: inst.pid, Logon: inst.logon, FullRights: inst.fullRights}
		if inst.logon != "" {
			session := inst.session
			s.LogonSession = &session
		}
		switch {
		case inst.uncertain || h.closed || !h.mayKeepLocked(inst):
			s.State = protocol.LevelStateStopping
			if inst.err != "" {
				s.Code, s.Reason = protocol.LevelCodeCleanupPending, cutText(inst.err, maxLevelReasonBytes)
			}
		case inst.ready:
			s.State = protocol.LevelStateRunning
		}
		return s
	}
	state := func(state, code, reason string) protocol.LevelStatus {
		return protocol.LevelStatus{State: state, Code: code, Reason: cutText(reason, maxLevelReasonBytes)}
	}
	waiting := func(code, reason string) protocol.LevelStatus { return state(protocol.LevelStateWaiting, code, reason) }
	if !h.grantedLocked(key, true) {
		return state(protocol.LevelStateNotAllowed, protocol.LevelCodeNoGrant, "this account may not have this level")
	}
	switch {
	case h.closed:
		return waiting(protocol.LevelCodeServiceStarting, "the service is stopping")
	case h.cfg.AdmissionHold != "":
		return waiting(protocol.LevelCodeServiceStarting, "the service starts nothing: "+h.cfg.AdmissionHold)
	}
	if key.level != protocol.LevelBackground {
		if s, settled := h.signInStatusLocked(key); settled {
			return s
		}
	}
	switch {
	case inst != nil:
		s := waiting(inst.code, inst.err)
		retry := inst.nextStart.Round(0).UTC()
		s.RetryAt = &retry
		return s
	case h.startingLocked(key):
		return state(protocol.LevelStateStarting, "", "")
	case !h.roomLocked(key.sid):
		return waiting(protocol.LevelCodeCapacity, fmt.Sprintf("the service has managers for %d accounts, its limit", maxTrackedUserAccounts))
	}
	return waiting(protocol.LevelCodeServiceStarting, "the service has not started it yet")
}

// signInStatusLocked is the state of a level in a session as far as the
// account's sign-ins settle it.
func (h *UserHost) signInStatusLocked(key userKey) (s protocol.LevelStatus, settled bool) {
	signedIn, useful := false, false
	for _, signIn := range h.sessions {
		if signIn.sid == key.sid {
			signedIn = true
			useful = useful || !signIn.uselessFor(key.level)
		}
	}
	allow, _ := h.admission.decision(key.sid)
	switch {
	case !signedIn:
		// Somebody can be signed in without the host knowing who.
		if !h.sessionsKnown {
			return protocol.LevelStatus{State: protocol.LevelStateWaiting, Code: protocol.LevelCodeServiceStarting, Reason: "the service has not looked at every session yet"}, true
		}
		for _, id := range slices.Sorted(maps.Keys(h.sessionObservations)) {
			if failure := h.sessionObservations[id].failure; failure.Stage != "" && failure.SID == "" {
				return protocol.LevelStatus{State: protocol.LevelStateWaiting, Code: protocol.LevelCodeLogonFailed, Reason: fmt.Sprintf("the user of session %d is unknown: %s", id, failure.Error)}, true
			}
		}
		return protocol.LevelStatus{State: protocol.LevelStateNotSignedIn, Code: protocol.LevelCodeNoSession, Reason: "the account is not signed in"}, true
	case useful || key.level == protocol.LevelSession && allow:
	case key.level == protocol.LevelSession:
		return protocol.LevelStatus{State: protocol.LevelStateNotAllowed, Code: protocol.LevelCodeNoUnitFiles, Reason: "the account has no unit files"}, true
	default:
		return protocol.LevelStatus{State: protocol.LevelStateUnavailable, Code: protocol.LevelCodeNoFullRights, Reason: "Windows has no token with Administrators enabled for this sign-in"}, true
	}
	if h.managers[key] == nil {
		for _, observation := range h.sessionObservations {
			if failure := observation.failure; key.level == protocol.LevelSession && failure.SID == key.sid {
				return protocol.LevelStatus{State: protocol.LevelStateWaiting, Code: protocol.LevelCodeLogonFailed, Reason: failure.Error}, true
			}
		}
	}
	return protocol.LevelStatus{}, false
}

// levelAccountsLocked is every level of each account that has a grant or an
// instance and, when unit files decide, of each account that is signed in.
// Caller holds h.mu.
func (h *UserHost) levelAccountsLocked() map[string]map[protocol.Level]protocol.LevelStatus {
	out := make(map[string]map[protocol.Level]protocol.LevelStatus)
	add := func(sid string) {
		// A grant for another spelling of a SID is for nobody.
		if out[sid] == nil && canonicalSID(sid) {
			out[sid] = h.accountLevelsLocked(sid)
		}
	}
	for sid := range h.lingerRecords {
		add(sid)
	}
	for sid := range h.admission.Users {
		add(sid)
	}
	if h.cfg.Levels != nil {
		for _, sid := range h.cfg.Levels.Accounts() {
			add(sid)
		}
	}
	for key := range h.managers {
		add(key.sid)
	}
	if h.admission.Mode == protocol.SessionAdmissionUnitFiles {
		for _, signIn := range h.sessions {
			add(signIn.sid)
		}
	}
	return out
}

func (h *UserHost) accountLevelsLocked(sid string) map[protocol.Level]protocol.LevelStatus {
	levels := make(map[protocol.Level]protocol.LevelStatus, len(protocol.Levels))
	for _, level := range protocol.Levels {
		levels[level] = h.levelStatusLocked(userKey{sid, level})
	}
	return levels
}

// levelsViewLocked is levelAccountsLocked for status, in a fixed order.
func (h *UserHost) levelsViewLocked() []protocol.AccountLevels {
	accounts, now := h.levelAccountsLocked(), h.cfg.Now()
	var out []protocol.AccountLevels
	for _, sid := range slices.Sorted(maps.Keys(accounts)) {
		out = append(out, protocol.AccountLevels{SID: sid, Written: now, Levels: accounts[sid]})
	}
	return out
}

// canonicalSID reports whether sid is written as Windows writes it, which is how
// it names files and pipes.
func canonicalSID(sid string) bool {
	parts := strings.Split(sid, "-") // S-1-, an authority and up to 15 numbers
	if len(parts) < 4 || len(parts) > 18 || parts[0] != "S" || parts[1] != "1" {
		return false
	}
	for _, part := range parts[2:] {
		n, err := strconv.ParseUint(part, 10, 32)
		if err != nil || strconv.FormatUint(n, 10) != part {
			return false
		}
	}
	return true
}
