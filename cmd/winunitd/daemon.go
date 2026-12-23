//lint:file-ignore SA4023 Non-Windows native API stubs always return errors; shared callers must check Windows results.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/PLN/winunitd/internal/journal"
	"github.com/PLN/winunitd/internal/manager"
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/servicing"
	"github.com/PLN/winunitd/internal/winevt"
)

// daemonJob is held for the process lifetime so KILL_ON_JOB_CLOSE still fires
// if winunitd is killed. On SCM stop, preshutdown, and console cancel it is
// closed after ordered unit stop so leftover children cannot outlive
// winunitd.exe (DESIGN.md §42, §66).
var daemonJob *runtime.DaemonJob

func serve(ctx context.Context, baseDir string, stderr io.Writer, sessions chan runtime.SessionChange, clock <-chan struct{}) (serveErr error) {
	return serveReady(ctx, baseDir, stderr, sessions, clock, nil)
}

func serveReady(ctx context.Context, baseDir string, stderr io.Writer, sessions chan runtime.SessionChange, clock <-chan struct{}, ready func()) (serveErr error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	job, err := runtime.OpenBrokerJob()
	if err != nil {
		noteStartupFailure(baseDir, nil, err)
		return err
	}
	daemonJob = job
	if err := job.AssignSelf(); err != nil {
		closeErr := job.Close()
		if closeErr == nil {
			daemonJob = nil
		}
		err = errors.Join(fmt.Errorf("assign daemon job: %w", err), closeErr)
		noteStartupFailure(baseDir, nil, err)
		return err
	}

	// The floor is evaluated before any admission: a held manager keeps its
	// endpoints for diagnosis and repair but starts no work this lifetime.
	hold := startupHold(baseDir, runningBuild())
	m, err := manager.New(manager.Config{BaseDir: baseDir, Daemon: job, DaemonEventEmit: winevt.Emit, AdmissionHold: hold})
	if err != nil {
		closeErr := job.Close()
		if closeErr == nil {
			daemonJob = nil
		}
		err = errors.Join(err, closeErr)
		noteStartupFailure(baseDir, nil, err)
		return err
	}

	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	logf := func(format string, args ...any) {
		fmt.Fprintf(stderr, "winunitd: "+format+"\n", args...)
	}
	runtime.SetLingerLogf(logf)
	admissionPath := filepath.Join(baseDir, "user-admission.json")
	admission, admissionErr := manager.LoadUserAdmission(admissionPath)
	if admissionErr != nil {
		logf("user admission policy: %v", admissionErr)
	}
	host := manager.NewUserHost(manager.UserHostConfig{
		Admission: admission,
		Exe:       exe,
		Daemon:    job,
		LingerDir: filepath.Join(baseDir, "linger"),
		Logf:      logf,
		// Session changes reach only this host; a logoff also ends system
		// units running on that session's logon (UserLogon=).
		OnSessionLogoff: m.SessionSignedOut,
		// The broker launches no user managers, so none of the user units
		// it would host starts. A user manager started directly with
		// --user-manager is outside the floor's scope.
		AdmissionHold: hold,
	})
	if hold != "" {
		logf("admission held: %s", hold)
		summary, _, _ := strings.Cut(hold, ":")
		m.RecordDaemonEvent(journal.DaemonEvent{Code: journal.DaemonEventAdmissionHeld, Reason: summary})
	}
	defer func() { cancel(); serveErr = errors.Join(serveErr, finish(baseDir, m, job, host, stderr)) }()

	rel, loadErr := m.Reload()
	if loadErr != nil {
		logf("load units: %v; control remains available for repair", loadErr)
	}
	if rel == nil {
		rel = &protocol.DaemonReloadResult{}
	}
	for _, e := range rel.Errors {
		fmt.Fprintf(stderr, "winunitd: %s\n", e)
	}
	if rel.Cycle != "" {
		fmt.Fprintf(stderr, "winunitd: ordering cycle: %s\n", rel.Cycle)
	}

	if sessions == nil {
		sessions = make(chan runtime.SessionChange, 32)
	}
	go runtime.WatchSessions(ctx, sessions)
	go host.Listen(ctx, sessions)
	go host.WatchUserAdmission(ctx, admissionPath)
	go watchClock(ctx, m, clock)

	lis, err := protocol.ListenControl()
	if err != nil {
		err = fmt.Errorf("listen: %w", err)
		noteStartupFailure(baseDir, m, err)
		return err
	}
	defer lis.Close()
	maintenanceLis, err := protocol.ListenPipe(protocol.MaintenancePipeName)
	if err != nil {
		err = fmt.Errorf("listen maintenance: %w", err)
		noteStartupFailure(baseDir, m, err)
		return err
	}
	defer maintenanceLis.Close()
	if loadErr == nil {
		logf("loaded %d units, listening on %s", rel.Loaded, protocol.DefaultPipeName)
	} else {
		logf("configuration rejected, listening on %s", protocol.DefaultPipeName)
	}

	ctrl := &manager.Control{Units: m, Users: host}
	serverErr := make(chan error, 1)
	go func() {
		err := serveControlEndpoints(ctx, lis, maintenanceLis, ctrl, protocol.DefaultAuthorizer(), ready)
		cancel() // listener failure also cancels unfinished boot work
		serverErr <- err
	}()
	// Control and SCM readiness precede workload activation. A waiting notify
	// unit must not hide status/stop, and invalid configuration remains repairable.
	startAdmittedWork(ctx, m, host, hold, loadErr, logf)
	return <-serverErr
}

func serveControlEndpoints(ctx context.Context, control, maintenance net.Listener, handler protocol.Handler, auth protocol.Authorizer, ready func()) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan error, 2)
	go func() { results <- protocol.Serve(ctx, control, handler, auth) }()
	go func() { results <- protocol.ServeMaintenance(ctx, maintenance, handler, auth) }()
	if ready != nil {
		ready()
	}
	first := <-results
	cancel()
	return errors.Join(first, <-results)
}

// runningBuild identifies this binary for the compatibility floor, with the
// same identity the floor verbs and the package helper use.
func runningBuild() servicing.Build {
	return servicing.Running()
}

// startAdmittedWork boots enabled units and starts user-manager
// reconciliation and lingering. A held manager starts neither; it keeps its
// endpoints until a restart. It returns the reconciliation worker's
// completion, or nil when nothing was started.
func startAdmittedWork(ctx context.Context, m *manager.Manager, host *manager.UserHost, hold string, loadErr error, logf func(string, ...any)) <-chan struct{} {
	if hold != "" {
		logf("no units or user managers start while admission is held")
		return nil
	}
	if loadErr == nil {
		if _, err := m.Boot(ctx); err != nil {
			logf("start %s: %v", manager.DefaultTarget, err)
		}
	}
	return startUserReconciliation(ctx, host)
}

// startupHold is why a system manager starting from baseDir must hold
// admission, or "" when it may admit work. The floor check also checks the
// data root; then each data directory must be as safe as the root.
func startupHold(baseDir string, build servicing.Build) string {
	if hold := servicing.AdmissionHold(servicing.FloorPath(baseDir), build); hold != "" {
		return hold
	}
	if err := servicing.CheckDataDirs(baseDir); err != nil {
		return "unsafe data directory: " + err.Error()
	}
	return ""
}

// The main serve path must reach finish even when initial token/account I/O is
// blocked. UserHost tracks accepted native work and rejects late launches after
// shutdown seals admission; this single startup worker needs no replacement.
func startUserReconciliation(ctx context.Context, host *manager.UserHost) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if ctx.Err() == nil {
			host.Reconcile()
		}
		if ctx.Err() == nil {
			host.StartLingering()
		}
	}()
	return done
}

// stopBudget leaves time to record a failed stop before SCM's own limit.
const stopBudget = runtime.PreshutdownTimeout - 5*time.Second

func finish(baseDir string, m *manager.Manager, job *runtime.DaemonJob, host *manager.UserHost, stderr io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), stopBudget)
	defer cancel()
	err := finishContext(ctx, m, job, host, stderr)
	noteStopFailure(baseDir, err)
	return err
}

// All shutdown phases share the SCM stop window. Expiration is a failure;
// unfinished native operations retain ownership until completion or process exit.
func finishContext(ctx context.Context, m *manager.Manager, job *runtime.DaemonJob, host *manager.UserHost, stderr io.Writer) error {
	var result error
	record := func(phase string, err error) {
		if err != nil {
			wrapped := fmt.Errorf("%s: %w", phase, err)
			fmt.Fprintf(stderr, "winunitd: %v\n", wrapped)
			result = errors.Join(result, wrapped)
		}
	}
	err := manager.ShutdownAll(ctx, m, host)
	record("shutdown", err)
	// Closing the job first ends its kill-on-close. With a launch still inside
	// the OS that stays in force until this process ends.
	if job != nil && !errors.Is(err, manager.ErrLaunchPending) {
		err := job.CloseContext(ctx)
		record("close daemon job", err)
		if err == nil && daemonJob == job {
			daemonJob = nil
		}
	}
	if err := ctx.Err(); err != nil && !errors.Is(result, err) {
		result = errors.Join(result, err)
	}
	return result
}

func watchClock(ctx context.Context, m *manager.Manager, clock <-chan struct{}) {
	if m == nil || clock == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-clock:
			if !ok {
				return
			}
			m.ClockChanged()
		}
	}
}
