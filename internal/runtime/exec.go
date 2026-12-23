package runtime

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/PLN/winunitd/internal/unit"
)

// ntstatusErrorSeverity is the NTSTATUS severity mask. Codes with the top
// two bits set (>= 0xC0000000) are error-severity NTSTATUS values used as
// process exit codes on crash (STATUS_ACCESS_VIOLATION 0xC0000005, etc.).
const ntstatusErrorSeverity = uint32(0xC0000000)

// ExitStatus is a process exit. Wait returns nil for code 0 and *ExitStatus
// for any other code, including NTSTATUS crash codes (>= 0xC0000000).
// SignalEquivalent classifies those crash codes as DESIGN.md §44
// signal-equivalent.
type ExitStatus struct {
	Code uint32
}

func (e *ExitStatus) Error() string {
	if e == nil {
		return "exit status 0"
	}
	if e.SignalEquivalent() {
		return fmt.Sprintf("%s: exit status %d", "signal-equivalent", e.Code)
	}
	return fmt.Sprintf("exit status %d", e.Code)
}

// Failed reports a non-zero exit.
func (e *ExitStatus) Failed() bool {
	return e != nil && e.Code != 0
}

// SignalEquivalent reports an NTSTATUS error-severity exit
// (DESIGN.md §44 signal-equivalent).
func (e *ExitStatus) SignalEquivalent() bool {
	return e != nil && e.Code >= ntstatusErrorSeverity
}

// StartSpec is a CreateProcess request for one unit invocation.
type StartSpec struct {
	Unit string
	Type unit.ServiceType
	Argv []string
	Dir  string
	// Env is the full environment block (KEY=value). Nil means inherit the
	// manager process environment.
	Env []string
	// TimeoutStart bounds CreateProcess for Type=simple. The manager bounds
	// oneshot completion and notify readiness separately, after attaching output.
	// Zero means no extra timeout.
	TimeoutStart time.Duration
	// Limits are applied to the unit Job Object (whole tree). Zero is today's job.
	Limits JobLimits
	// Assigned, if set, is called once the process is in its unit job and
	// before it runs, so its owner is known before the process can act. It
	// must not block. Only the Windows launcher calls it.
	Assigned func(pid int, job Job)
	// User, if set, names the account the process runs as (User=): a SID or
	// DOMAIN\name. The launcher logs it on by S4U for this process alone and
	// releases that logon with the process. Empty keeps the manager's account.
	User string
	// UserSession asks for the token of a signed-in session of User first and
	// S4U only after that fails (UserLogon=session-or-s4u). The process stays
	// in session 0 either way.
	UserSession bool
	// UserLogonOf, if set, is a running process of User started by this
	// launcher, for the ExecStop helper of its invocation. The new process
	// shares that process's account session and nothing logs on; the session
	// is released when both have closed. If the session cannot be shared any
	// more, a session logon's token is duplicated into an account session of
	// its own, and an S4U logon is repeated.
	UserLogonOf Process
}

// Job is a per-unit Job Object (DESIGN.md §5.1). Closing or killing it
// tears down the whole process tree. Breakaway is not permitted.
type Job interface {
	Contains(pid int) (bool, error)
	PIDs() ([]int, error)
	Kill() error
	Close() error
	LimitFlags() (uint32, error)
	QueryLimits() (JobObjectLimits, error)
	// ResourceLimitC is closed when MemoryMax= or ProcessLimit= is hit.
	// Nil when those limits are omitted.
	ResourceLimitC() <-chan struct{}
	ResourceLimitHit() bool
}

// Process is one started unit invocation.
type Process interface {
	PID() int
	Alive() bool
	Job() Job
	Stdout() io.ReadCloser
	Stderr() io.ReadCloser
	Wait(ctx context.Context) error
	// ExitCode is the main-process exit after Wait has observed it.
	ExitCode() (code uint32, exited bool)
	// Stop kills the unit job (whole tree) and waits up to timeout for the
	// main process and all assigned descendants to exit before closing handles.
	Stop(timeout time.Duration) error
	Close() error
}

// waitJobEmpty verifies that no process remains listed in the job. Callers
// must also wait on captured process handles: list removal can precede signaling.
// A query failure is uncertainty, not evidence of an empty job.
func waitJobEmpty(ctx context.Context, job Job) error {
	if job == nil {
		return nil
	}
	return waitProcessListEmpty(ctx, job.PIDs)
}

func waitProcessListEmpty(ctx context.Context, query func() ([]int, error)) error {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		ids, err := query()
		if err != nil {
			return fmt.Errorf("confirm unit job exit: %w", err)
		}
		if len(ids) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for unit job exit: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

// Launcher starts a unit into its own Job Object and returns without waiting
// for oneshot completion. Callers attach output before waiting for exit.
// A non-nil process returned with an error still transfers ownership: cleanup
// failed, and the caller must retain it for a Stop retry.
type Launcher interface {
	Start(ctx context.Context, spec StartSpec) (Process, error)
}

// NewLauncher returns the platform launcher. daemon, if non-nil, is the M4
// daemon job: unit processes are assigned to it so they nest under strict
// ownership on modern Windows.
func NewLauncher(daemon *DaemonJob) Launcher {
	return newLauncher(daemon)
}

// DefaultLauncher is NewLauncher(nil).
func DefaultLauncher() Launcher {
	return NewLauncher(nil)
}
