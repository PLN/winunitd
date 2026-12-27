package protocol

import (
	"fmt"
	"time"
)

// Level names one of the managers an account can have. Each level has its own
// token, units, journal and control pipe.
type Level string

const (
	// LevelBackground runs in session 0 with the account's full rights.
	LevelBackground Level = "background"
	// LevelSession runs in the user's session with the session's own rights.
	LevelSession Level = "session"
	// LevelSessionAdmin runs in the user's session with full rights.
	LevelSessionAdmin Level = "session-admin"
)

// Levels lists every level in the order they are reported.
var Levels = []Level{LevelBackground, LevelSession, LevelSessionAdmin}

// FeatureUserLevels is the capability of a service and a user manager that
// know levels.
const FeatureUserLevels = "user-levels"

// ParseLevel accepts exactly the three level names.
func ParseLevel(value string) (Level, error) {
	for _, level := range Levels {
		if value == string(level) {
			return level, nil
		}
	}
	return "", fmt.Errorf("unknown level %q: use background, session or session-admin", value)
}

// UserLevelPipeName is the control pipe of one level of an account.
func UserLevelPipeName(sid string, level Level) string {
	return `\\.\pipe\winunitd\user\` + sid + `\` + string(level) + `\control`
}

// States of a level.
const (
	LevelStateRunning     = "running"
	LevelStateStarting    = "starting"
	LevelStateStopping    = "stopping"
	LevelStateWaiting     = "waiting"
	LevelStateNotSignedIn = "not-signed-in"
	LevelStateNotAllowed  = "not-allowed"
	LevelStateUnavailable = "unavailable"
)

// Codes that say why a level is not running.
const (
	LevelCodeNoGrant         = "no-grant"
	LevelCodeNoSession       = "no-session"
	LevelCodeNoUnitFiles     = "no-unit-files"
	LevelCodeNoFullRights    = "no-full-rights"
	LevelCodeLogonFailed     = "logon-failed"
	LevelCodeLaunchFailed    = "launch-failed"
	LevelCodeStoreRefused    = "store-refused"
	LevelCodeCapacity        = "capacity"
	LevelCodeCrashed         = "crashed"
	LevelCodeCleanupPending  = "cleanup-pending"
	LevelCodeServiceStarting = "service-starting"
)

// Logons a user manager can run on.
const (
	LevelLogonS4U     = "s4u"
	LevelLogonSession = "session"
)

// LevelStatus is what the service knows about one level of an account. It is
// the row of the account's state file and of the system status.
type LevelStatus struct {
	State        string     `json:"state"`
	Code         string     `json:"code,omitempty"`
	Reason       string     `json:"reason,omitempty"`
	RetryAt      *time.Time `json:"retryAt,omitempty"`
	InstanceID   string     `json:"instanceId,omitempty"`
	PID          int        `json:"pid,omitempty"`
	Logon        string     `json:"logon,omitempty"`
	LogonSession *uint32    `json:"logonSession,omitempty"`
	FullRights   *bool      `json:"fullRights,omitempty"`
}

// AccountLevels is the content of levels\<SID>.json in the data root and one
// account's entry in the system status.
type AccountLevels struct {
	SID     string                `json:"sid"`
	Written time.Time             `json:"written"`
	Levels  map[Level]LevelStatus `json:"levels"`
}

// Values of ServiceLevels.SessionAdmission: who gets a session manager at
// sign-in. They are the modes of user-admission.json.
const (
	SessionAdmissionExplicit  = "explicit"
	SessionAdmissionUnitFiles = "unit-files"
)

// ServiceLevels is the content of levels\service.json. The service writes it
// last at its start: with the running service's process ID in it, the account
// files are complete.
type ServiceLevels struct {
	Version          string    `json:"version"`
	PID              int       `json:"pid"`
	Started          time.Time `json:"started"`
	SessionAdmission string    `json:"sessionAdmission"`
}
