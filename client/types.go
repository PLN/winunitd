package client

import (
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/userlevel"
)

// Protocol name and version spoken by this client.
const (
	ProtocolName    = protocol.Name
	ProtocolVersion = protocol.Version
)

// Control methods, as listed in CapabilitiesResult.Protocol.Methods.
const (
	MethodStart           = protocol.MethodStart
	MethodStop            = protocol.MethodStop
	MethodRestart         = protocol.MethodRestart
	MethodStatus          = protocol.MethodStatus
	MethodSnapshot        = protocol.MethodSnapshot
	MethodEnable          = protocol.MethodEnable
	MethodDisable         = protocol.MethodDisable
	MethodListUnits       = protocol.MethodListUnits
	MethodListTimers      = protocol.MethodListTimers
	MethodLogs            = protocol.MethodLogs
	MethodDaemonReload    = protocol.MethodDaemonReload
	MethodVerify          = protocol.MethodVerify
	MethodEnableLinger    = protocol.MethodEnableLinger
	MethodDisableLinger   = protocol.MethodDisableLinger
	MethodOperation       = protocol.MethodOperation
	MethodCancelOperation = protocol.MethodCancelOperation
	MethodMaintenance     = protocol.MethodMaintenance
	MethodCapabilities    = protocol.MethodCapabilities
	MethodUnitOfProcess   = protocol.MethodUnitOfProcess
)

// Error codes carried by *Error.
const (
	CodeInvalidRequest   = protocol.CodeInvalidRequest
	CodeMethodNotFound   = protocol.CodeMethodNotFound
	CodeInvalidParams    = protocol.CodeInvalidParams
	CodeNotFound         = protocol.CodeNotFound
	CodePermissionDenied = protocol.CodePermissionDenied
	CodeFailed           = protocol.CodeFailed
	CodeProtocolMismatch = protocol.CodeProtocolMismatch
	CodeBusy             = protocol.CodeBusy
)

// Feature names in CapabilitiesResult.Features.
const (
	FeatureExecStop       = protocol.FeatureExecStop
	FeatureRestartBackoff = protocol.FeatureRestartBackoff
	FeatureJobLimits      = protocol.FeatureJobLimits
	FeatureLingerS4U      = protocol.FeatureLingerS4U
	FeatureUserLevels     = protocol.FeatureUserLevels
)

// Level names one of the managers a user can have. Each has its own rights,
// units and logs.
type Level = protocol.Level

// The levels.
const (
	LevelBackground   = protocol.LevelBackground
	LevelSession      = protocol.LevelSession
	LevelSessionAdmin = protocol.LevelSessionAdmin
)

// LevelState is what the service last recorded about one level of a user.
type LevelState = userlevel.LevelState

// Values of LevelState.State.
const (
	LevelStateRunning     = protocol.LevelStateRunning
	LevelStateStarting    = protocol.LevelStateStarting
	LevelStateStopping    = protocol.LevelStateStopping
	LevelStateWaiting     = protocol.LevelStateWaiting
	LevelStateNotSignedIn = protocol.LevelStateNotSignedIn
	LevelStateNotAllowed  = protocol.LevelStateNotAllowed
	LevelStateUnavailable = protocol.LevelStateUnavailable
)

// Values of LevelState.Code.
const (
	LevelCodeNoGrant         = protocol.LevelCodeNoGrant
	LevelCodeNoSession       = protocol.LevelCodeNoSession
	LevelCodeNoUnitFiles     = protocol.LevelCodeNoUnitFiles
	LevelCodeNoFullRights    = protocol.LevelCodeNoFullRights
	LevelCodeLogonFailed     = protocol.LevelCodeLogonFailed
	LevelCodeLaunchFailed    = protocol.LevelCodeLaunchFailed
	LevelCodeStoreRefused    = protocol.LevelCodeStoreRefused
	LevelCodeCapacity        = protocol.LevelCodeCapacity
	LevelCodeCrashed         = protocol.LevelCodeCrashed
	LevelCodeCleanupPending  = protocol.LevelCodeCleanupPending
	LevelCodeServiceStarting = protocol.LevelCodeServiceStarting
)

// LevelError is why DialUserLevel did not connect: the level's state as far as
// it is known, and in Err one of the outcomes below with what caused it.
type LevelError = userlevel.LevelError

// The outcomes of asking for a level, for errors.Is.
var (
	// ErrLevelNotAllowed: nothing grants the user this level.
	ErrLevelNotAllowed = userlevel.ErrLevelNotAllowed
	// ErrNotSignedIn: the level runs while the user is signed in.
	ErrNotSignedIn = userlevel.ErrNotSignedIn
	// ErrNoSuchLevel: the user cannot have this level on this machine.
	ErrNoSuchLevel = userlevel.ErrNoSuchLevel
	// ErrLevelNotRunning: the manager is starting, stopping or waiting for its
	// next try. LevelError has the code, the reason and RetryAt.
	ErrLevelNotRunning = userlevel.ErrLevelNotRunning
	// ErrCallerNotAllowed: this caller may not use the manager, or not ask.
	ErrCallerNotAllowed = userlevel.ErrCallerNotAllowed
	// ErrLevelsUnsupported: the installed winunitd is older than levels.
	ErrLevelsUnsupported = userlevel.ErrLevelsUnsupported
	// ErrAvailabilityUnknown: none of the above is certain; try again. It never
	// means that a job on this level has ended.
	ErrAvailabilityUnknown = userlevel.ErrAvailabilityUnknown
)

// Error is a manager's refusal of a request.
type Error = protocol.Error

// Request parameters.
type (
	UnitParams          = protocol.UnitParams
	StatusParams        = protocol.StatusParams
	OperationParams     = protocol.OperationParams
	LogsParams          = protocol.LogsParams
	VerifyParams        = protocol.VerifyParams
	LingerParams        = protocol.LingerParams
	UnitOfProcessParams = protocol.UnitOfProcessParams
)

// Results and the types they contain.
type (
	CapabilitiesResult    = protocol.CapabilitiesResult
	ProtocolCapabilities  = protocol.ProtocolCapabilities
	StatusResult          = protocol.StatusResult
	MachineStatus         = protocol.MachineStatus
	ConfigIssue           = protocol.ConfigIssue
	UserManagerStatus     = protocol.UserManagerStatus
	UserRecoveryStatus    = protocol.UserRecoveryStatus
	AccountLevels         = protocol.AccountLevels
	LevelStatus           = protocol.LevelStatus
	DaemonEvent           = protocol.DaemonEvent
	MaintenanceResult     = protocol.MaintenanceResult
	UnitStatus            = protocol.UnitStatus
	RestartBudget         = protocol.RestartBudget
	NativeProxyStatus     = protocol.NativeProxyStatus
	TimerStatus           = protocol.TimerStatus
	TimerActivationStatus = protocol.TimerActivationStatus
	ListUnitsResult       = protocol.ListUnitsResult
	ListTimersResult      = protocol.ListTimersResult
	UnitResult            = protocol.UnitResult
	EnableResult          = protocol.EnableResult
	OperationResult       = protocol.OperationResult
	DaemonReloadResult    = protocol.DaemonReloadResult
	VerifyResult          = protocol.VerifyResult
	Issue                 = protocol.Issue
	LogsResult            = protocol.LogsResult
	LogEntry              = protocol.LogEntry
	LingerResult          = protocol.LingerResult
	UnitOfProcessResult   = protocol.UnitOfProcessResult
	SnapshotResult        = protocol.SnapshotResult
	UnitSnapshot          = protocol.UnitSnapshot
	UserHostSnapshot      = protocol.UserHostSnapshot
	UserSessionFailure    = protocol.UserSessionFailure
	UserSessionSnapshot   = protocol.UserSessionSnapshot
)
