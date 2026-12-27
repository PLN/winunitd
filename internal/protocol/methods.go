package protocol

import (
	"fmt"
	"regexp"
	"slices"
)

// Control methods match the winctl verbs (DESIGN.md §13, §74).
const (
	MethodStart           = "start"
	MethodStop            = "stop"
	MethodRestart         = "restart"
	MethodStatus          = "status"
	MethodSnapshot        = "snapshot"
	MethodEnable          = "enable"
	MethodDisable         = "disable"
	MethodListUnits       = "list-units"
	MethodListTimers      = "list-timers"
	MethodLogs            = "logs"
	MethodDaemonReload    = "daemon-reload"
	MethodVerify          = "verify"
	MethodEnableLinger    = "enable-linger"
	MethodDisableLinger   = "disable-linger"
	MethodOperation       = "operation"
	MethodCancelOperation = "cancel-operation"
	MethodMaintenance     = "maintenance"
	MethodCapabilities    = "capabilities"
	MethodUnitOfProcess   = "unit-of-process"
)

// Methods is the full set of control verbs.
var Methods = []string{
	MethodStart,
	MethodStop,
	MethodRestart,
	MethodStatus,
	MethodSnapshot,
	MethodEnable,
	MethodDisable,
	MethodListUnits,
	MethodListTimers,
	MethodLogs,
	MethodDaemonReload,
	MethodVerify,
	MethodEnableLinger,
	MethodDisableLinger,
	MethodOperation,
	MethodCancelOperation,
	MethodMaintenance,
	MethodCapabilities,
	MethodUnitOfProcess,
}

var knownMethods = func() map[string]bool {
	m := make(map[string]bool, len(Methods))
	for _, name := range Methods {
		m[name] = true
	}
	return m
}()

// KnownMethod reports whether name is a control verb.
func KnownMethod(name string) bool {
	return knownMethods[name]
}

// LingerMethod reports whether name is an admin linger verb. These run
// on the system pipe only (not winctl --user).
func LingerMethod(name string) bool {
	return name == MethodEnableLinger || name == MethodDisableLinger
}

// AdministrativeMethod requires an administrator or LocalSystem peer.
func AdministrativeMethod(name string) bool {
	return LingerMethod(name) || name == MethodMaintenance
}

const MaxMaintenanceTimeoutMS int64 = 180000

// Zero selects the default aggregate 180-second maintenance deadline.
type MaintenanceParams struct {
	TimeoutMS int64 `json:"timeoutMS,omitempty"`
}
type MaintenanceResult struct {
	State     string `json:"state"`
	StartedAt string `json:"startedAt"`
	Deadline  string `json:"deadline"`
	Error     string `json:"error,omitempty"`
}

// CapabilitiesResult identifies the answering manager's build and what this
// endpoint enforces. It is static for the process lifetime and does not query
// units, Windows state, or files. Build fields are the same on every endpoint
// of one binary; methods, features and user-manager modes describe the
// answering endpoint. A name is listed only when the endpoint enforces it;
// names are never reused with another meaning. Capabilities describe the
// build, not qualification. A daemon that answers method-not-found predates
// this query and reports no capability.
type CapabilitiesResult struct {
	Product string `json:"product"`
	Version string `json:"version"`
	// Commit is the VCS revision embedded at build time. It is omitted, and
	// Modified is unknown, for a binary built without VCS data.
	Commit   string `json:"commit,omitempty"`
	Modified *bool  `json:"modified,omitempty"`
	Go       string `json:"go"`
	Platform string `json:"platform"`
	// Scope is "system" or "user": the endpoint that answered.
	Scope string `json:"scope"`
	// Level is the level a user manager serves. It is empty on the system
	// endpoint and for a user manager that was not started for a level.
	Level Level `json:"level,omitempty"`
	// Protocol lists the methods this endpoint implements, independent of the
	// caller's permission to invoke them.
	Protocol ProtocolCapabilities `json:"protocol"`
	// FormatVersions are the accepted [Unit] FormatVersion values.
	FormatVersions []int `json:"formatVersions"`
	// Features are sorted contract names such as exec-stop.
	Features []string `json:"features"`
	// JobLimits are directives applied to a managed process service's Job
	// Object. Process-level settings such as IoPriority are not listed.
	JobLimits []string `json:"jobLimits"`
	// UserManagerModes are the user-manager token modes, as reported by
	// status, that the system endpoint launches. Empty on user endpoints.
	UserManagerModes []string `json:"userManagerModes"`
	// ExperimentalUserManagerModes are implemented token modes outside
	// supported release claims. Empty on user endpoints.
	ExperimentalUserManagerModes []string `json:"experimentalUserManagerModes"`
	// Directives are the recognized names per section. Format, kind, and
	// type rules still apply; verify reports them for a concrete file.
	Directives map[string][]string `json:"directives"`
}

// Feature names in CapabilitiesResult.Features. A build lists a name only
// when it enforces that contract.
const (
	// FeatureExecStop: ExecStop= runs one cooperative stop helper.
	FeatureExecStop = "exec-stop"
	// FeatureRestartBackoff: format-2 RestartBackoff=exponential with RestartMaxDelaySec=.
	FeatureRestartBackoff = "restart-backoff"
	// FeatureJobLimits: JobLimits directives are applied to the Job Object of
	// each managed process service. Native proxies do not reach this path.
	FeatureJobLimits = "job-limits"
	// FeatureLingerS4U (system endpoint): lingering users get a headless user
	// manager from an S4U logon.
	FeatureLingerS4U = "linger-s4u"
	// FeatureUnitUserS4U (system endpoint): User= in a system unit runs its
	// processes as that account through an S4U logon.
	FeatureUnitUserS4U = "unit-user-s4u"
	// FeatureUnitUserSession (system endpoint): UserLogon=session-or-s4u
	// starts a User= unit with the token of a signed-in session of its account
	// when there is one, in session 0, and ends the invocation at sign-out.
	FeatureUnitUserSession = "unit-user-session"
)

// Validate checks the identity and structure of a capability reply.
// Unknown additional fields are accepted. A reply without a commit comes from
// a binary built without version-control data: it is valid, but it cannot
// satisfy a clean-release floor, which needs a matching commit and an
// explicit modified=false.
func (r *CapabilitiesResult) Validate() error {
	switch {
	case r == nil:
		return fmt.Errorf("empty capability reply")
	case r.Product != "winunitd":
		return fmt.Errorf("capability reply names product %q", r.Product)
	case r.Version == "" || r.Go == "" || r.Platform == "":
		return fmt.Errorf("capability reply lacks version, compiler or platform")
	case r.Scope != "system" && r.Scope != "user":
		return fmt.Errorf("capability reply has scope %q", r.Scope)
	case r.Protocol.Name != Name || r.Protocol.Version != Version:
		return fmt.Errorf("capability reply describes protocol %q version %d", r.Protocol.Name, r.Protocol.Version)
	case !slices.Contains(r.Protocol.Methods, MethodCapabilities):
		return fmt.Errorf("capability reply does not list its own method")
	case len(r.FormatVersions) == 0 || r.Directives == nil:
		return fmt.Errorf("capability reply lacks unit format information")
	case r.Features == nil || r.JobLimits == nil || r.UserManagerModes == nil || r.ExperimentalUserManagerModes == nil:
		return fmt.Errorf("capability reply lacks feature lists")
	case r.Commit == "" && r.Modified != nil:
		return fmt.Errorf("capability reply reports a modified state without a commit")
	case r.Commit != "" && !revisionPattern.MatchString(r.Commit):
		return fmt.Errorf("capability reply has malformed commit %q", r.Commit)
	}
	return nil
}

var revisionPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// ProtocolCapabilities is the control protocol this manager serves.
type ProtocolCapabilities struct {
	Name    string   `json:"name"`
	Version int      `json:"version"`
	Methods []string `json:"methods"`
}

// UnitParams is the body for verbs that take a unit name.
type UnitParams struct {
	Unit string `json:"unit"`
}

// ListUnitsParams is the body for list-units.
type ListUnitsParams struct{}

// ListUnitsResult is the list-units payload.
type ListUnitsResult struct {
	Units []UnitStatus `json:"units"`
}

// ListTimersParams is the body for list-timers.
type ListTimersParams struct{}

// ListTimersResult is the list-timers payload.
type ListTimersResult struct {
	Timers []TimerStatus `json:"timers"`
}

// TimerStatus is one timer in list-timers.
type TimerStatus struct {
	Activation          *TimerActivationStatus `json:"activation,omitempty"`
	StorageState        string                 `json:"storageState,omitempty"`
	ScheduleState       string                 `json:"scheduleState,omitempty"`
	StorageError        string                 `json:"storageError,omitempty"`
	ConfigRevision      string                 `json:"configRevision,omitempty"`
	ArmedConfigRevision string                 `json:"armedConfigRevision,omitempty"`
	// TimerLastFailure is why the last activation of the armed timer failed. The
	// next successful one and a stop of the timer clear it.
	TimerLastFailure   string `json:"timerLastFailure,omitempty"`
	TimerLastFailureAt string `json:"timerLastFailureAt,omitempty"`

	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Path        string `json:"path,omitempty"`
	LoadState   string `json:"loadState"`
	ActiveState string `json:"activeState"`
	Enabled     bool   `json:"enabled"`
	Unit        string `json:"unit,omitempty"` // activated service
	Next        string `json:"next,omitempty"`
	Last        string `json:"last,omitempty"`
}

type TimerActivationStatus struct {
	ID        string `json:"id"`
	Unit      string `json:"unit"`
	Result    string `json:"result"`
	Scheduled string `json:"scheduled"`
	Actual    string `json:"actual"`
}

// StatusParams is the body for status. An empty Unit requests machine status.
type StatusParams struct {
	Unit string `json:"unit,omitempty"`
}

// StatusResult is either machine status or a single unit.
type StatusResult struct {
	Machine *MachineStatus `json:"machine,omitempty"`
	Unit    *UnitStatus    `json:"unit,omitempty"`
}

// MachineStatus is the daemon-wide view (DESIGN.md §46).
type MachineStatus struct {
	LogEvictedFiles     uint64 `json:"logEvictedFiles,omitempty"`
	LogEvictedBytes     uint64 `json:"logEvictedBytes,omitempty"`
	NativeProbes        int    `json:"nativeProbes,omitempty"`
	ConfigRevision      string `json:"configRevision,omitempty"`
	LogDroppedRecords   uint64 `json:"logDroppedRecords,omitempty"`
	LogDroppedBytes     uint64 `json:"logDroppedBytes,omitempty"`
	LogStorageErrors    uint64 `json:"logStorageErrors,omitempty"`
	LogLastStorageError string `json:"logLastStorageError,omitempty"`
	// Daemon-log counters count records the durable log dropped or failed to
	// write. DaemonEvents are the last events, at most 16, since the start of
	// the previous manager, without those about a repaired problem. Snapshot
	// does not include either observation.
	DaemonLogDroppedRecords uint64        `json:"daemonLogDroppedRecords,omitempty"`
	DaemonLogDroppedBytes   uint64        `json:"daemonLogDroppedBytes,omitempty"`
	DaemonLogErrors         uint64        `json:"daemonLogErrors,omitempty"`
	DaemonLogLastError      string        `json:"daemonLogLastError,omitempty"`
	DaemonEvents            []DaemonEvent `json:"daemonEvents,omitempty"`

	// State is "running", or "degraded" while the manager runs with a
	// configuration problem: see ConfigError and ConfigIssues.
	State string `json:"state"`
	// ConfigError is why the last load or reload was not accepted. The
	// configuration accepted before it, if any, is still in use.
	ConfigError string `json:"configError,omitempty"`
	// ConfigIssues are the units that cannot run as configured, by name. Status
	// reports them; snapshot does not. ConfigIssuesOmitted counts those beyond
	// the first 128; list-units has them all.
	ConfigIssues        []ConfigIssue `json:"configIssues,omitempty"`
	ConfigIssuesOmitted int           `json:"configIssuesOmitted,omitempty"`
	// UnitDirectory is where this manager reads unit files. Status reports
	// it; snapshot does not.
	UnitDirectory  string               `json:"unitDirectory,omitempty"`
	UnitsLoaded    int                  `json:"unitsLoaded"`
	UnitsActive    int                  `json:"unitsActive"`
	UnitsFailed    int                  `json:"unitsFailed"`
	TimersLoaded   int                  `json:"timersLoaded"`
	UserManagers   int                  `json:"userManagers,omitempty"`
	Lingering      int                  `json:"lingering,omitempty"`
	LingerState    string               `json:"lingerState,omitempty"`
	LingerError    string               `json:"lingerError,omitempty"`
	UserNativeWork int                  `json:"userNativeWork,omitempty"`
	UserRecovery   []UserRecoveryStatus `json:"userRecovery,omitempty"`
	// UserInstances and UserRecovery have at most one entry per account: the
	// manager that the pipe name without a level reaches or would reach.
	// UserLevels has every level of an account.
	UserInstances []UserManagerStatus `json:"userInstances,omitempty"`
	UserLevels    []AccountLevels     `json:"userLevels,omitempty"`
	// UserAdmissionError is why user-admission.json could not be loaded; the
	// policy before it, or none, is in use. UserSessionFailures are the signed-in
	// sessions whose user manager could not be started.
	UserAdmissionError string `json:"userAdmissionError,omitempty"`
	// UserLevelsError is the same for user-levels.json.
	UserLevelsError            string               `json:"userLevelsError,omitempty"`
	UserSessionFailures        []UserSessionFailure `json:"userSessionFailures,omitempty"`
	OmittedUserSessionFailures int                  `json:"omittedUserSessionFailures,omitempty"`
	Maintenance                *MaintenanceResult   `json:"maintenance,omitempty"`
	// Level and the fields after it are set by a user manager that the service
	// started for one level of an account. InstanceID identifies this start of
	// the manager. ManagerLogon is the logon it runs on, "s4u" or "session", and
	// ManagerLogonSession the session of that logon. FullRights says whether
	// Administrators is enabled in its token.
	Level               Level   `json:"level,omitempty"`
	InstanceID          string  `json:"instanceId,omitempty"`
	ManagerLogon        string  `json:"managerLogon,omitempty"`
	ManagerLogonSession *uint32 `json:"managerLogonSession,omitempty"`
	FullRights          *bool   `json:"fullRights,omitempty"`
	// AdmissionHold is why this manager accepts no starts and launches no
	// user managers, for example a build below the compatibility floor.
	// Empty means admission is not held for that reason. It clears only when
	// the manager process restarts.
	AdmissionHold string `json:"admissionHold,omitempty"`
}

// ConfigIssue is one unit that cannot run as configured.
type ConfigIssue struct {
	Unit   string `json:"unit"`
	Reason string `json:"reason"`
}

// UserManagerStatus is a copied user-host decision, not a fresh kernel query.
// Mode/session identify the selected token and do not follow later logons.
type UserManagerStatus struct {
	InstanceID          string `json:"instanceId,omitempty"`
	AdmissionRevision   uint64 `json:"admissionRevision"`
	LingerRevision      uint64 `json:"lingerRevision"`
	SID                 string `json:"sid"`
	Mode                string `json:"mode,omitempty"`
	SessionID           uint32 `json:"sessionId"`
	PID                 int    `json:"pid,omitempty"`
	State               string `json:"state"`
	InteractiveSessions int    `json:"interactiveSessions"`
}

type UserRecoveryStatus struct {
	InstanceID    string `json:"instanceId,omitempty"`
	SID           string `json:"sid"`
	State         string `json:"state"`
	NextAttemptAt string `json:"nextAttemptAt,omitempty"`
	Error         string `json:"error,omitempty"`
}

// RestartBudget is the accepted start-limit and restart policy copied with
// lifecycle state. Burst 0 or a non-positive interval is unlimited, and then
// Remaining is omitted. The policy is the Restart= value when the unit has a
// service section. No environment values or unit-file text are included.
type RestartBudget struct {
	Policy         string  `json:"policy,omitempty"`
	IntervalSec    float64 `json:"intervalSec"`
	Burst          int     `json:"burst"`
	StartsInWindow int     `json:"startsInWindow"`
	Remaining      *int    `json:"remaining,omitempty"`
	MaxDelaySec    float64 `json:"maxDelaySec,omitempty"`
}

// DaemonEvent is one accepted daemon-log record. It is a machine-status
// observation, not part of the decision snapshot. Fields are allowlisted;
// environment values, store URIs, and parser dumps are omitted before this
// value is published.
type DaemonEvent struct {
	Timestamp           string `json:"timestamp,omitempty"`
	Code                string `json:"code"`
	Unit                string `json:"unit,omitempty"`
	InvocationID        string `json:"invocationId,omitempty"`
	OperationID         string `json:"operationId,omitempty"`
	ConfigRevision      string `json:"configRevision,omitempty"`
	LoadState           string `json:"loadState,omitempty"`
	ActiveState         string `json:"activeState,omitempty"`
	Health              string `json:"health,omitempty"`
	Reason              string `json:"reason,omitempty"`
	RestartAttempt      uint32 `json:"restartAttempt,omitempty"`
	StartLimitBurst     *int   `json:"startLimitBurst,omitempty"`
	StartLimitRemaining *int   `json:"startLimitRemaining,omitempty"`
}

// UnitStatus is one loaded unit (DESIGN.md §24, §45). MainPID identifies the
// accepted owned process until cleanup releases it; it is not a fresh liveness
// query. Native proxies report their separate query result. InvocationID is the
// last unit-start UUID.
// Resource metrics are not reported. Legacy/native CPU controls and IoPriority are the
// configured unit-file values when set (cheap; not a live Job Object query).
type UnitStatus struct {
	LogEvictedFiles        uint64             `json:"logEvictedFiles,omitempty"`
	LogEvictedBytes        uint64             `json:"logEvictedBytes,omitempty"`
	NativeProxy            *NativeProxyStatus `json:"nativeProxy,omitempty"`
	RestartAttempt         uint32             `json:"restartAttempt,omitempty"`
	RestartDelaySec        float64            `json:"restartDelaySec,omitempty"`
	RestartBudget          *RestartBudget     `json:"restartBudget,omitempty"`
	WindowsCPUWeight       uint32             `json:"windowsCPUWeight,omitempty"`
	WindowsCPUQuota        uint32             `json:"windowsCPUQuota,omitempty"`
	NativeObservationError string             `json:"nativeObservationError,omitempty"`
	LastOperationID        string             `json:"lastOperationId,omitempty"`
	Health                 string             `json:"health,omitempty"`
	ProbeFailures          int                `json:"probeFailures,omitempty"`
	// ConfigRevision is empty when no loaded definition is accepted. The
	// invocation field identifies the last captured service definition, even
	// after stop. ArmedConfigRevision identifies the installed native watch or
	// armed timer separately; it clears when that ownership is released.
	ConfigRevision           string                 `json:"configRevision,omitempty"`
	InvocationConfigRevision string                 `json:"invocationConfigRevision,omitempty"`
	ArmedConfigRevision      string                 `json:"armedConfigRevision,omitempty"`
	TimerStorageState        string                 `json:"timerStorageState,omitempty"`
	TimerScheduleState       string                 `json:"timerScheduleState,omitempty"`
	TimerStorageError        string                 `json:"timerStorageError,omitempty"`
	TimerActivation          *TimerActivationStatus `json:"timerActivation,omitempty"`
	TimerLastFailure         string                 `json:"timerLastFailure,omitempty"` // as in TimerStatus
	TimerLastFailureAt       string                 `json:"timerLastFailureAt,omitempty"`

	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Kind        string `json:"kind"`
	Path        string `json:"path,omitempty"`
	// LoadState is "error" for a unit file that was left out at startup.
	LoadState   string `json:"loadState"`
	ActiveState string `json:"activeState"`
	// ConfigError is why this unit cannot run as configured.
	ConfigError string `json:"configError,omitempty"`
	// SubState is the manager lifecycle phase; native proxy queries may overlay ActiveState.
	SubState string `json:"subState,omitempty"`
	// TerminationUncertain means owned resource cleanup is pending or unconfirmed.
	TerminationUncertain bool     `json:"terminationUncertain,omitempty"`
	PendingCleanup       []string `json:"pendingCleanup,omitempty"`
	Enabled              bool     `json:"enabled"`
	MainPID              int      `json:"mainPid,omitempty"`
	// User is the User= account of the definition that owns the invocation,
	// UserSID the SID that invocation resolved it to.
	User    string `json:"user,omitempty"`
	UserSID string `json:"userSid,omitempty"`
	// UserLogon is the logon of the running invocation's process, "s4u" or
	// "session"; UserSession, for "session", the session whose token it used.
	// Both are set only while the invocation owns a process.
	UserLogon    string `json:"userLogon,omitempty"`
	UserSession  uint32 `json:"userSession,omitempty"`
	InvocationID string `json:"invocationId,omitempty"`
	// Level and InstanceID are those of the manager, as in MachineStatus.
	// Status reports them; list-units does not.
	Level      Level  `json:"level,omitempty"`
	InstanceID string `json:"instanceId,omitempty"`
	// StartedAt is when the main process of the current or last invocation was
	// created; without a process, when the start succeeded. Restarts counts the
	// automatic restarts since the last start that was not automatic.
	StartedAt string `json:"startedAt,omitempty"`
	Restarts  uint64 `json:"restarts,omitempty"`
	// The last exit stays until the next one. LastExitCode is nil when the
	// code is not known. All of these start empty with each manager; the
	// unit's journal keeps the history.
	LastExitAt     string  `json:"lastExitAt,omitempty"`
	LastExitCode   *uint32 `json:"lastExitCode,omitempty"`
	LastExitReason string  `json:"lastExitReason,omitempty"`

	Error               string `json:"error,omitempty"`
	LogDroppedRecords   uint64 `json:"logDroppedRecords,omitempty"`
	LogDroppedBytes     uint64 `json:"logDroppedBytes,omitempty"`
	LogStorageErrors    uint64 `json:"logStorageErrors,omitempty"`
	LogLastStorageError string `json:"logLastStorageError,omitempty"`
	Reason              string `json:"reason,omitempty"` // DESIGN.md §44
	Next                string `json:"next,omitempty"`
	Last                string `json:"last,omitempty"`
	// Configured [Service] R2 limits (unit file; not a live Job Object query).
	CPUWeight  uint32 `json:"cpuWeight,omitempty"`
	CPUQuota   uint32 `json:"cpuQuota,omitempty"` // N from CPUQuota=N%
	IoPriority string `json:"ioPriority,omitempty"`
}

// UnitResult is the payload for start, stop, and restart.
type UnitResult struct {
	OperationID string `json:"operationId,omitempty"`
	Unit        string `json:"unit"`
	ActiveState string `json:"activeState"`
	Error       string `json:"error,omitempty"`
}

// OperationParams identifies a retained transaction in this manager instance.
type OperationParams struct {
	ID string `json:"id"`
}

// OperationResult is a copied operation outcome, independent of current unit
// lifecycle state. Completed history is bounded and does not survive restart.
type OperationResult struct {
	DeadlineAt         string `json:"deadlineAt,omitempty"`
	CancellationReason string `json:"cancellationReason,omitempty"`
	ID                 string `json:"id"`
	Unit               string `json:"unit"`
	Action             string `json:"action"`
	Origin             string `json:"origin"`
	State              string `json:"state"`
	ConfigRevision     string `json:"configRevision"`
	StartedAt          string `json:"startedAt"`
	CompletedAt        string `json:"completedAt,omitempty"`
	Error              string `json:"error,omitempty"`
	ErrorTruncated     bool   `json:"errorTruncated,omitempty"`
}

// UnitOfProcessParams is the body for unit-of-process.
type UnitOfProcessParams struct {
	PID int `json:"pid"`
}

// UnitOfProcessResult names the unit of the answering manager whose Job
// Object holds a process: the unit's workload job, which includes the main
// process's descendants, or its ExecStop helper's job. The manager holds one
// process handle for the whole query, so the membership and the creation time
// describe the same process. Native proxy units and user managers have no unit
// job here and never match; ask a user manager about its own units.
//
// A caller that opened its own handle to the process can compare
// ProcessCreatedAt with GetProcessTimes on that handle to rule out PID reuse.
type UnitOfProcessResult struct {
	PID int `json:"pid"`
	// Scope is "system" or "user": the manager that answered. SID is the
	// user manager's user.
	Scope string `json:"scope"`
	SID   string `json:"sid,omitempty"`
	Unit  string `json:"unit"`
	// InvocationID is the unit invocation that owns the job.
	InvocationID string `json:"invocationId,omitempty"`
	// Main is true for the unit's main process. StopHelper is true for a
	// process in the ExecStop helper's job; Main is then false.
	Main       bool `json:"main"`
	StopHelper bool `json:"stopHelper,omitempty"`
	// ProcessCreatedAt is the creation time from GetProcessTimes, in UTC
	// RFC 3339 with the FILETIME's full 100-nanosecond precision.
	ProcessCreatedAt string `json:"processCreatedAt"`
}

// EnableResult is the payload for enable and disable.
type EnableResult struct {
	Unit    string   `json:"unit"`
	Enabled bool     `json:"enabled"`
	Targets []string `json:"targets,omitempty"`
}

// LogsParams is the body for logs (DESIGN.md §22).
//
// Since is a lower bound: RFC3339 (nano or second), YYYY-MM-DD (UTC
// midnight), a Go duration subtracted from now ("1h"), or "N <unit> ago".
// Empty means no lower bound. A non-empty value that does not parse is
// invalid-params (not ignored).
//
// Follow requests a short server wait for new lines after Cursor. There
// is no streaming RPC; winctl --follow polls. Cursor is opaque and comes
// from a previous LogsResult.
type LogsParams struct {
	Unit   string `json:"unit"`
	Follow bool   `json:"follow,omitempty"`
	Since  string `json:"since,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

// LogsResult is a snapshot of stored journal entries (DESIGN.md §22).
// Cursor is passed back on the next page when More is true, or the next
// poll when following. Historical v1 entries may lack severity/session/user SID;
// current raw captures also have unknown severity, independently of stream.
type LogsResult struct {
	Unit    string     `json:"unit"`
	Entries []LogEntry `json:"entries"`
	Cursor  string     `json:"cursor,omitempty"`
	More    bool       `json:"more,omitempty"` // fetch the next page using Cursor
}

// LogEntry is one journal fragment. Continuation and Partial expose v=3
// fragment boundaries; older records default these fields to false.
type LogEntry struct {
	Timestamp    string `json:"timestamp,omitempty"`
	Unit         string `json:"unit,omitempty"`
	PID          int    `json:"pid,omitempty"`
	Stream       string `json:"stream,omitempty"`
	Message      string `json:"message"`
	InvocationID string `json:"invocationId,omitempty"`
	Severity     string `json:"severity,omitempty"`
	Session      string `json:"session,omitempty"`
	UserSID      string `json:"userSid,omitempty"`
	Continuation bool   `json:"continuation,omitempty"`
	Partial      bool   `json:"partial,omitempty"`
}

// DaemonReloadParams is the body for daemon-reload.
type DaemonReloadParams struct{}

// DaemonReloadResult is the daemon-reload payload (DESIGN.md §33).
type DaemonReloadResult struct {
	ConfigRevision string `json:"configRevision,omitempty"`

	Loaded int      `json:"loaded"`
	Errors []string `json:"errors,omitempty"`
	Cycle  string   `json:"cycle,omitempty"`
}

// VerifyParams is the body for verify of a loaded unit (by name).
// Path-based verify stays in winctl and does not use the pipe.
type VerifyParams struct {
	Unit string `json:"unit"`
}

// VerifyResult is the verify payload.
type VerifyResult struct {
	Name   string  `json:"name"`
	OK     bool    `json:"ok"`
	Issues []Issue `json:"issues,omitempty"`
}

// Issue is a parse/verify diagnostic in the protocol.
type Issue struct {
	Path     string `json:"path,omitempty"`
	Line     int    `json:"line,omitempty"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

// LingerParams is the body for enable-linger and disable-linger.
// User is a username (DOMAIN\account) or an NT SID.
type LingerParams struct {
	User string `json:"user"`
}

// LingerResult is the payload for enable-linger and disable-linger.
type LingerResult struct {
	SID       string `json:"sid"`
	User      string `json:"user,omitempty"`
	Lingering bool   `json:"lingering"`
}
