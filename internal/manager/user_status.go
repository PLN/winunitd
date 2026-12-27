package manager

import (
	"slices"
	"strings"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
)

// User-manager token modes reported by status and capabilities.
const (
	userModeInteractive      = "interactive"
	userModeInteractiveAdmin = "interactive-admin"
	userModeHeadlessS4U      = "headless-s4u"
	userModeHeadlessSession  = "headless-session"
	userModeHeadlessStoreURI = "headless-store-uri"
)

// userLogon is what a manager runs on, taken from the token of its launch.
type userLogon struct {
	mode       string
	logon      string // protocol.LevelLogonS4U or protocol.LevelLogonSession
	session    uint32 // the session of that logon; zero when it has none
	fullRights *bool  // nil while not known
}

func (h *UserHost) logonOf(level protocol.Level, token *runtime.UserToken) userLogon {
	if token == nil {
		return userLogon{}
	}
	l := userLogon{mode: "unknown", logon: protocol.LevelLogonSession, session: token.SessionID}
	switch token.Source {
	case runtime.LingerTokenPathS4U:
		l = userLogon{mode: userModeHeadlessS4U, logon: protocol.LevelLogonS4U}
	case runtime.LingerTokenPathStoreURI:
		l = userLogon{mode: userModeHeadlessStoreURI, logon: protocol.LevelLogonS4U}
	case runtime.LingerTokenPathSession:
		l.mode = userModeHeadlessSession
	case "":
		l.mode = userModeInteractive
		if level == protocol.LevelSessionAdmin {
			l.mode = userModeInteractiveAdmin
		}
	}
	if h.cfg.FullRights != nil {
		if full, err := h.cfg.FullRights(token); err == nil {
			l.fullRights = &full
		} else {
			h.cfg.Logf("rights of the %s token of %s: %v", level, token.Info.SID, err)
		}
	}
	return l
}

type userDecisionSnapshot struct {
	running, native          int
	lingering                int
	lingerState, lingerError string
	instances                []protocol.UserManagerStatus
	recovery                 []protocol.UserRecoveryStatus
	admissionError           string
	sessionFailures          []protocol.UserSessionFailure
	omittedFailures          int
	levels                   []protocol.AccountLevels
	levelsError              string
}

// oldNameKeyLocked is the manager of an account that callers of the pipe name
// without a level reach: a session manager that has the name keeps it, else it is
// the background manager's while the account lingers. Status has one row per
// account, for this one. Caller holds h.mu.
func (h *UserHost) oldNameKeyLocked(sid string) userKey {
	background, session := userKey{sid, protocol.LevelBackground}, userKey{sid, protocol.LevelSession}
	if inst := h.managers[session]; inst != nil && inst.proc != nil && inst.oldName {
		return session
	}
	if h.managers[background] != nil || h.lingeringLocked(sid) {
		return background
	}
	return session
}

// markOldNamesLocked notes which session managers get that name: they take it
// once the service says that the account has no background level.
func (h *UserHost) markOldNamesLocked() {
	for key, inst := range h.managers {
		if key.level == protocol.LevelSession && inst.proc != nil && !h.lingeringLocked(key.sid) && h.managers[userKey{key.sid, protocol.LevelBackground}] == nil {
			inst.oldName = true
		}
	}
}

// Copy one bounded decision view without filesystem or process-handle queries.
// A running decision is revised by reconciliation after an observed process exit.
func (h *UserHost) decisionSnapshot() userDecisionSnapshot {
	var result userDecisionSnapshot
	if h == nil {
		return result
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.decisionSnapshotLocked()
}

func (h *UserHost) decisionSnapshotLocked() userDecisionSnapshot {
	var result userDecisionSnapshot
	result.native = len(h.nativeWork)
	result.lingering = len(h.lingerRecords)
	result.admissionError = h.admissionError
	result.levels = h.levelsViewLocked()
	if h.cfg.Levels != nil {
		result.levelsError = h.cfg.Levels.LastError()
	}
	result.sessionFailures, result.omittedFailures = h.sessionFailuresLocked()
	if h.store != nil {
		result.lingerState = "pending"
		if h.lingerKnown {
			result.lingerState = "ready"
		}
		if h.lingerError != "" {
			result.lingerState = "degraded"
			result.lingerError = h.lingerError
		}
	}
	sessions := make(map[string]int)
	for _, signIn := range h.sessions {
		sessions[signIn.sid]++
	}
	for key, inst := range h.managers {
		if key != h.oldNameKeyLocked(key.sid) {
			continue
		}
		state := "starting"
		switch {
		case inst.uncertain:
			state = "cleanup"
		case inst.proc != nil:
			state = "running"
			result.running++
		case inst.err != "":
			state = "waiting"
		}
		result.instances = append(result.instances, protocol.UserManagerStatus{InstanceID: inst.id, AdmissionRevision: inst.admissionRevision, LingerRevision: inst.lingerRevision, SID: key.sid, Mode: inst.mode, SessionID: inst.session, PID: inst.pid, State: state, InteractiveSessions: sessions[key.sid]})
		if state != "running" {
			r := protocol.UserRecoveryStatus{InstanceID: inst.id, SID: key.sid, State: state, Error: inst.err}
			if state == "waiting" && !inst.nextStart.IsZero() {
				r.NextAttemptAt = inst.nextStart.UTC().Format(time.RFC3339Nano)
			}
			result.recovery = append(result.recovery, r)
		}
	}
	slices.SortFunc(result.instances, func(a, b protocol.UserManagerStatus) int { return strings.Compare(a.SID, b.SID) })
	slices.SortFunc(result.recovery, func(a, b protocol.UserRecoveryStatus) int { return strings.Compare(a.SID, b.SID) })
	return result
}
