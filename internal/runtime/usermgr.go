package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
)

const userManagerFlag = "--user-manager"

// UserManagerStopLimit is how long a user manager may take to stop after it was
// asked to. What is left of it then is terminated.
const UserManagerStopLimit = 30 * time.Second

// ErrNoStopRequest is returned by RequestStop for a process that has no way to
// be asked.
var ErrNoStopRequest = errors.New("user manager cannot be asked to stop")

// UserManagerStopper is a UserManagerProc that can be asked to stop in order.
// The request does not wait; Kill is still needed to confirm the end of the
// process tree and to release what the launch holds.
type UserManagerStopper interface {
	RequestStop() error
}

// UserManagerSpec launches winunitd --user-manager <SID>.
type UserManagerSpec struct {
	SID         string
	Token       *UserToken
	Exe         string
	ExtraArgs   []string
	Env         []string // nil resolves the target token's environment without broker inheritance
	Daemon      *DaemonJob
	LoadProfile bool // retain Windows-owned interactive/headless profile lifetime
	// cmdArgv, if set, is the full CreateProcessAsUser command (exe +
	// args) and skips UserManagerArgs. Tests use it to launch ping the
	// same way the unit-path listener regression does. Production is nil.
	//lint:ignore U1000 Used by the Windows launcher and native tests only.
	cmdArgv []string
	// suspended, if set, runs after native creation and job placement while the
	// primary thread is still suspended. Native tests hold it to overlap policy
	// or shutdown with a real unresumed process. Production is nil.
	//lint:ignore U1000 Used by the Windows launcher and native tests only.
	suspended func(pid int)
	// stopEvent gives the process an event to ask it to stop. Only a user
	// manager gets one, not the profile keeper of a unit with User=.
	//lint:ignore U1000 Used by the Windows launcher only.
	stopEvent bool
}

// UserManagerProc is one running per-user manager process.
type UserManagerProc interface {
	PID() int
	SID() string
	Alive() bool
	// Kill confirms process-tree exit before releasing handles; failures retain
	// ownership for retry.
	Kill() error
	Wait(ctx context.Context) error
}

// UserManagerLauncher starts a user manager. Production uses
// CreateProcessAsUser with a WTS token. A non-nil process returned with an error
// transfers unfinished cleanup ownership to the caller, which must retry Kill.
type UserManagerLauncher func(spec UserManagerSpec) (UserManagerProc, error)

// UserManagerArgs is the child command line after exe.
func UserManagerArgs(sid string, extra []string) []string {
	args := []string{userManagerFlag, sid}
	return append(args, extra...)
}

func validateUserManagerSpec(spec UserManagerSpec) error {
	if !protocol.ValidSID(spec.SID) {
		return fmt.Errorf("invalid user manager SID %q", spec.SID)
	}
	if spec.Exe == "" {
		return fmt.Errorf("user manager executable path required")
	}
	return nil
}
