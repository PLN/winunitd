package userlevel

import (
	"errors"
	"fmt"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
)

// The outcomes of asking for a level that is not there.
var (
	ErrLevelNotAllowed     = errors.New("the account is not allowed to have this level")
	ErrNotSignedIn         = errors.New("the account is not signed in")
	ErrNoSuchLevel         = errors.New("the account cannot have this level on this machine")
	ErrLevelNotRunning     = errors.New("the level is not running")
	ErrCallerNotAllowed    = errors.New("the caller has no access to this account's manager or its state")
	ErrLevelsUnsupported   = errors.New("the installed winunitd does not know levels")
	ErrAvailabilityUnknown = errors.New("cannot tell whether the level is available")
)

// LevelState is what the service last recorded about one level of an account.
type LevelState struct {
	Level        protocol.Level
	State        string    // one of the LevelState constants
	Code         string    // why it is not running, one of the LevelCode constants
	Reason       string    // for people; do not parse
	RetryAt      time.Time // earliest next try; zero when none
	InstanceID   string    // this start of the manager; empty when none
	PID          int
	Logon        string // "s4u" or "session"
	LogonSession uint32 // the session whose sign-in it runs on
	FullRights   *bool  // nil while not known
}

// StateOf is the record of one level as a LevelState.
func StateOf(level protocol.Level, status protocol.LevelStatus) LevelState {
	state := LevelState{
		Level: level, State: status.State, Code: status.Code, Reason: status.Reason,
		InstanceID: status.InstanceID, PID: status.PID, Logon: status.Logon, FullRights: status.FullRights,
	}
	if status.RetryAt != nil {
		state.RetryAt = *status.RetryAt
	}
	if status.LogonSession != nil {
		state.LogonSession = *status.LogonSession
	}
	return state
}

// LevelError is why a level's manager could not be reached. Err matches one of
// the outcomes above; the state is empty where the service's record of the
// level was not available or did not matter.
type LevelError struct {
	LevelState
	Err error
}

func (e *LevelError) Error() string {
	text := fmt.Sprintf("level %s: %v", e.Level, e.Err)
	if e.State != "" {
		text += "; state " + e.State
	}
	if e.Code != "" {
		text += ", " + e.Code
	}
	if e.Reason != "" {
		text += ": " + e.Reason
	}
	if !e.RetryAt.IsZero() {
		text += "; next try " + e.RetryAt.Local().Format("2006-01-02 15:04:05")
	}
	return text
}

func (e *LevelError) Unwrap() error { return e.Err }
