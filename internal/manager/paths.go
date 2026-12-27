package manager

import (
	"os"
	"path/filepath"
	"time"

	"github.com/PLN/winunitd/internal/eventlog"
	"github.com/PLN/winunitd/internal/journal"
	"github.com/PLN/winunitd/internal/notify"
	"github.com/PLN/winunitd/internal/pathwatch"
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/registry"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/timers"
	"github.com/PLN/winunitd/internal/unit"
)

const (
	unitsDirName   = "units"
	enabledDirName = "enabled"
	journalDirName = "journal"
	runtimeDirName = "runtime"
	lingerDirName  = "linger"
)

// Config is the on-disk layout for a manager instance.
type Config struct {
	// OperationTimeout overrides the aggregate accepted-operation budget.
	// Zero derives a budget from the captured plan, with a five-minute floor.
	// It bounds response waiting; uncancellable native work retains ownership.
	OperationTimeout time.Duration
	// MaxStartTransactions bounds admitted start plans; zero selects 32.
	// Stop/shutdown do not consume this capacity.
	MaxStartTransactions int
	// MaxStopTransactions reserves separate explicit-stop capacity; zero is 32.
	// Manager shutdown and restart's admitted teardown do not consume it.
	MaxStopTransactions int
	// BaseDir is the data root. Production uses C:\ProgramData\winunitd
	// (DESIGN.md §7, §12, §22). Tests pass a temporary directory.
	// Layout: units\, enabled\, journal\, runtime\, linger\, daemon\.
	BaseDir string
	// Launch starts unit processes. Nil uses runtime.NewLauncher(Daemon).
	Launch runtime.Launcher
	// LookupAccount resolves a User= account before each start. Nil uses
	// runtime.LookupAccountName. Tests inject a fake.
	LookupAccount func(name string) (runtime.UserInfo, error)
	// SessionSignedIn reports whether the account sid is still signed in to a
	// session whose token a User= process uses (UserLogon=session-or-s4u). Nil
	// uses runtime.SessionSignedIn. Tests inject a fake.
	SessionSignedIn func(session uint32, sid string) bool
	// JournalOpen constructs the owned store; nil uses journal.Open. A returned
	// store transfers to the manager, including cleanup if later setup fails.
	// Qualification fixtures can inject storage faults through this factory.
	JournalOpen func(string) (*journal.Store, error)
	// DaemonLogWrite, when non-nil, observes each encoded daemon-log record
	// before the file write. A stall or error stays on the log writer.
	// Record and lifecycle callers do not wait for it. Nil writes the file only.
	DaemonLogWrite func([]byte) error
	// DaemonEventEmit, when non-nil, receives each accepted daemon-log view
	// from the writer, including when the file write fails. It is the
	// Windows-visible channel for the same allowlisted events. Nil skips it.
	// The function must not wait or record another daemon event.
	DaemonEventEmit func(journal.DaemonEventView)
	// PreviousCrash is how the previous run of this manager crashed, from
	// journal.ArmCrashFile. The first load records it as a daemon event.
	PreviousCrash string
	// Daemon is the M4 daemon Job Object. Unit processes nest under it.
	Daemon *runtime.DaemonJob
	// Clock drives the timer scheduler and manager waits for RestartSec,
	// WatchdogSec, TimeoutStartSec, TimeoutStopSec, and operation budgets. Zero uses
	// timers.DefaultClock(). Tests inject timers.Fake so Advance fires
	// those waits without sleeping on the real clock (issue #28).
	Clock timers.Clock
	// HasInteractiveSession reports whether a suitable interactive
	// session exists for this manager. Nil means yes (system manager
	// and tests that do not care). User managers set this so
	// RequiresInteractiveSession=yes units skip when headless, and so
	// graphical-session.target can be driven from SIDHasInteractiveSession.
	HasInteractiveSession func() bool
	// NotifyListen receives the invocation ID and opens its notify pipe.
	// Nil uses notify.Listen (named pipe on Windows, fake TCP on Linux).
	NotifyListen notify.ListenFunc
	// NotifySID is the unit-process user SID for the notify pipe DACL.
	// Empty uses the current process user on Windows.
	NotifySID string
	// AdmissionHold, when non-empty, keeps start admission closed for the
	// life of this manager and is reported as machine status admissionHold.
	// No explicit, boot, timer, watch or recovery start is accepted; stop,
	// status, reload and verify remain available. The daemon sets it when the
	// running build is below the persisted compatibility floor (#262). Only
	// a manager restart reopens admission, as after global maintenance.
	AdmissionHold string
	// UserScope is true for a per-user manager (winunitd --user-manager).
	// It loads graphical-session.target and starts/stops it from session
	// tracking. The system manager stays false (identity vs session stay
	// separate; one manager per SID already). Type=scm and
	// Type=scheduled-task are rejected here.
	UserScope bool
	// Level is what a user manager that serves one level of an account reports
	// about itself. Nil is a manager without a level.
	Level *UserLevel
	// SessionID returns the Windows session ID to store on journal lines
	// (decimal string). Nil uses runtime.SIDSession(NotifySID) when
	// UserScope. Tests inject a fake. Empty is allowed (linger without
	// a session, or unknown).
	SessionID func() string
	// SCM orchestrates Type=scm proxy units (DESIGN.md §51). Nil uses
	// runtime.DefaultSCM(). It never creates, changes, or deletes SCM
	// configuration. Tests inject a fake so Linux does not call a real SCM.
	SCM runtime.SCM
	// Tasks orchestrates Type=scheduled-task proxy units (DESIGN.md §52).
	// Nil uses runtime.DefaultTaskScheduler(). It never creates, changes,
	// or deletes task definitions. Tests inject a fake so Linux does not
	// call a real Task Scheduler.
	Tasks runtime.TaskScheduler
	// RegistryOpen opens a registry key+subtree watch. Nil uses
	// registry.OpenWatch (Windows RegNotifyChangeKeyValue; stub on Linux).
	// Tests inject a fake so Linux can exercise start-on-change.
	RegistryOpen registry.OpenFunc
	// EventLogOpen opens an Event Log push subscription. Nil uses
	// eventlog.OpenSubscribe (Windows EvtSubscribe; stub on Linux).
	// Tests inject a fake so Linux can exercise start-on-match.
	EventLogOpen eventlog.OpenFunc
	// PathOpen opens a PathChanged= file/directory watch. Nil uses
	// pathwatch.OpenWatch (Windows ReadDirectoryChangesW; stub on Linux).
	// Tests inject a fake so Linux can exercise start-on-change.
	PathOpen pathwatch.OpenFunc
	// PathExists reports whether a PathExists= path exists. Nil uses
	// pathwatch.Exists. Tests inject a stub so Linux can exercise
	// create-to-satisfy without Windows paths on disk.
	PathExists pathwatch.ExistsFunc
	// PathExistsOpen opens a PathExists= creation/deletion watch. Nil uses
	// pathwatch.OpenExistsWatch (Windows ReadDirectoryChangesW on the
	// nearest existing ancestor; stub on Linux). A missing target is OK.
	PathExistsOpen pathwatch.OpenFunc
}

// UserLevel describes a user manager that was started for one level of an
// account. The service says everything but FullRights on the command line.
type UserLevel struct {
	Level        protocol.Level
	InstanceID   string
	Logon        string // protocol.LevelLogonS4U or protocol.LevelLogonSession
	LogonSession *uint32
	FullRights   bool // Administrators is enabled in the manager's own token
}

// DefaultBaseDir is C:\ProgramData\winunitd when ProgramData is set.
func DefaultBaseDir() string {
	if pd := os.Getenv("ProgramData"); pd != "" {
		return filepath.Join(pd, "winunitd")
	}
	return `C:\ProgramData\winunitd`
}

// DefaultUserBaseDir is %LOCALAPPDATA%\winunitd (DESIGN.md §7).
func DefaultUserBaseDir() string {
	if la := os.Getenv("LOCALAPPDATA"); la != "" {
		return filepath.Join(la, "winunitd")
	}
	if up := os.Getenv("USERPROFILE"); up != "" {
		return filepath.Join(up, "AppData", "Local", "winunitd")
	}
	return filepath.Join(os.TempDir(), "winunitd")
}

func (c Config) UnitsDir() string {
	return filepath.Join(c.BaseDir, unitsDirName)
}

func (c Config) EnabledDir() string {
	return filepath.Join(c.BaseDir, enabledDirName)
}

func (c Config) EnabledPath(target, unitName string) string {
	return filepath.Join(c.EnabledDir(), unit.NormalizeName(target), unit.NormalizeName(unitName))
}

func (c Config) JournalDir() string {
	return filepath.Join(c.BaseDir, journalDirName)
}

func (c Config) DaemonLogPath() string {
	return journal.DaemonLogPath(c.BaseDir)
}

func (c Config) RuntimeDir() string {
	return filepath.Join(c.BaseDir, runtimeDirName)
}

func (c Config) TimerStateDir() string {
	return filepath.Join(c.RuntimeDir(), "timers")
}

func (c Config) LingerDir() string {
	return filepath.Join(c.BaseDir, lingerDirName)
}
