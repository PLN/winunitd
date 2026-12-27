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
	"github.com/PLN/winunitd/internal/userlevel"
	"github.com/PLN/winunitd/internal/winevt"
)

// daemonJob is held for the process lifetime so KILL_ON_JOB_CLOSE still fires
// if winunitd is killed. On SCM stop, preshutdown, and console cancel it is
// closed after ordered unit stop so leftover children cannot outlive
// winunitd.exe (DESIGN.md §42, §66).
var daemonJob *runtime.DaemonJob

func serve(ctx context.Context, baseDir string, stderr io.Writer, sessionWake, clock <-chan struct{}) (serveErr error) {
	return serveReady(ctx, baseDir, stderr, sessionWake, clock, nil)
}

func serveReady(ctx context.Context, baseDir string, stderr io.Writer, sessionWake, clock <-chan struct{}, ready func()) (serveErr error) {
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
	previousCrash, crashFileErr := journal.ArmCrashFile(baseDir)
	m, err := manager.New(manager.Config{BaseDir: baseDir, Daemon: job, DaemonEventEmit: winevt.Emit, AdmissionHold: hold, PreviousCrash: previousCrash})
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
	stores := runtime.NewUserStores(runtime.UserStoresConfig{DataRoot: baseDir, Exe: exe, Daemon: job, Logf: logf})
	levels := manager.OpenUserLevelPolicy(filepath.Join(baseDir, "user-levels.json"))
	if reason := levels.LastError(); reason != "" {
		logf("user levels policy: %s", reason)
	}
	host := manager.NewUserHost(manager.UserHostConfig{
		Admission:      admission,
		AdmissionError: admissionErr,
		Exe:            exe,
		Daemon:         job,
		LingerDir:      filepath.Join(baseDir, "linger"),
		// The upgrade list is of who lingered before the first change.
		BeforeLingerChange: stores.LoadUpgradeList,
		Logf:               logf,
		ProbeUserUnits:     stores.UnitFilesPresent,
		Levels:             levels,
		FullToken:          runtime.QueryFullUserToken,
		BorrowToken:        runtime.BorrowSessionToken,
		FullRights:         runtime.FullRights,
		PrepareStore:       stores.Prepare,
		OpenLevelFiles:     func() (manager.LevelFiles, error) { return userlevel.NewStore(baseDir) },
		Answers: func(ctx context.Context, sid string, level protocol.Level, instance string) error {
			return levelAnswers(ctx, protocol.UserLevelPipeName(sid, level), level, instance)
		},
		// Session changes reach only this host; a logoff also ends system
		// units running on that session's logon (UserLogon=).
		OnSessionLogoff: m.SessionSignedOut,
		ReportStop: func(reason string) {
			m.RecordDaemonEvent(journal.DaemonEvent{Code: journal.DaemonEventStopFailed, Reason: reason})
		},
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
	var served serveResult
	defer func() { cancel(); serveErr = errors.Join(serveErr, finish(baseDir, served, m, job, host, stderr)) }()

	rel, loadErr := m.Reload()
	noteCrashFile(m, stderr, crashFileErr)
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

	if hold == "" {
		// Before a session is seen: every decision needs all grants, and a
		// session manager's directory depends on the upgrade list.
		if err := stores.LoadUpgradeList(); err != nil {
			logf("%v", err)
		}
		if err := host.LoadGrants(); err != nil {
			logf("list linger records: %v", err)
		}
	}
	sessions := make(chan runtime.SessionChange, 32)
	go runtime.WatchSessions(ctx, sessionWake, sessions)
	go host.Listen(ctx, sessions)
	go host.WatchUserAdmission(ctx, admissionPath)
	go watchClock(ctx, m, clock)

	lis, err := protocol.ListenControl()
	if err != nil {
		err = fmt.Errorf("listen: %w", err)
		noteStartupFailure(baseDir, m, err)
		return err
	}
	m.ReportUnclosedRun()
	maintenanceLis, err := protocol.ListenPipe(protocol.MaintenancePipeName)
	if err != nil {
		_ = lis.Close()
		err = fmt.Errorf("listen maintenance: %w", err)
		noteStartupFailure(baseDir, m, err)
		return err
	}
	if loadErr == nil {
		logf("loaded %d units, listening on %s", rel.Loaded, protocol.DefaultPipeName)
	} else {
		logf("configuration rejected, listening on %s", protocol.DefaultPipeName)
	}

	ctrl := &manager.Control{Units: m, Users: host, ReportStops: func(err error) { noteStopFailure(baseDir, err) }}
	serving := make(chan serveResult, 1)
	go func() {
		result := serveControlEndpoints(ctx, lis, maintenanceLis, ctrl, protocol.DefaultAuthorizer(), ready)
		cancel() // listener failure also cancels unfinished boot work
		serving <- result
	}()
	// Control and SCM readiness precede workload activation. A waiting notify
	// unit must not hide status/stop, and invalid configuration remains repairable.
	startAdmittedWork(ctx, m, host, hold, loadErr, logf)
	// Endpoints that only close late are recorded by finish, but are no failure
	// of the service: SCM would start it again in the middle of an upgrade.
	served = <-serving
	return served.err
}

func serveControlEndpoints(ctx context.Context, control, maintenance net.Listener, handler protocol.Handler, auth protocol.Authorizer, ready func()) serveResult {
	return serveEndpoints(ctx, ready,
		func(ctx context.Context) error { return protocol.Serve(ctx, control, handler, auth) },
		func(ctx context.Context) error { return protocol.ServeMaintenance(ctx, maintenance, handler, auth) })
}

// endpointCloseLimit bounds the wait for the control endpoints to close, so
// that a listener stuck inside the OS cannot keep the units from being stopped.
// Tests shorten it.
var endpointCloseLimit = 5 * time.Second

var errEndpointsOpen = errors.New("closing the control endpoints did not finish")

// serveResult is how serving the control endpoints ended.
type serveResult struct {
	err     error     // a cancellation when a requested stop ended it
	open    error     // errEndpointsOpen when not every endpoint closed in time
	stopped time.Time // when the stop was requested or an endpoint failed
}

// all is everything that went wrong, or the cancellation when nothing did.
func (r serveResult) all() error {
	if r.open != nil && runtime.IsCancellation(r.err) {
		return r.open
	}
	return errors.Join(r.err, r.open)
}

// serveEndpoints runs the endpoints until ctx ends or one of them fails, and
// then waits at most endpointCloseLimit for all. Each endpoint owns closing its
// listener: a second Close would wait for a stuck first one.
func serveEndpoints(ctx context.Context, ready func(), endpoints ...func(context.Context) error) serveResult {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan error, len(endpoints))
	for _, serve := range endpoints {
		go func() { results <- serve(ctx) }()
	}
	if ready != nil {
		ready()
	}
	var failed, late error
	record := func(err error) {
		if !runtime.IsCancellation(err) {
			failed = errors.Join(failed, err)
		}
	}
	open := len(endpoints)
	select {
	case err := <-results:
		record(err)
		open--
	case <-ctx.Done():
	}
	stopped := time.Now()
	cancel()
	limit := time.NewTimer(endpointCloseLimit)
	defer limit.Stop()
	for ; open > 0; open-- {
		select {
		case err := <-results:
			record(err)
			continue
		case <-limit.C:
			late = errEndpointsOpen
		}
		break
	}
	if failed == nil {
		failed = ctx.Err()
	}
	return serveResult{err: failed, open: late, stopped: stopped}
}

// runningBuild identifies this binary for the compatibility floor, with the
// same identity the floor verbs and the package helper use.
func runningBuild() servicing.Build {
	return servicing.Running()
}

// levelAnswers returns nil when the user manager that was launched as instance
// answers on pipe, the pipe of its level.
func levelAnswers(ctx context.Context, pipe string, level protocol.Level, instance string) error {
	conn, err := protocol.DialPipe(ctx, pipe)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	status, err := protocol.NewClient(conn).Status(ctx, "")
	if err != nil {
		return err
	}
	if m := status.Machine; m == nil || m.Level != level || m.InstanceID != instance {
		return errors.New("another manager answers")
	}
	return nil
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

// userStopBudget is the same for a user manager, which has no host, before the
// system manager terminates it.
const userStopBudget = runtime.UserManagerStopLimit - 5*time.Second

// finish stops everything within what is left of its budget since served ended,
// and records what failed, also in serving. served is zero when nothing served.
func finish(baseDir string, served serveResult, m *manager.Manager, job *runtime.DaemonJob, host *manager.UserHost, stderr io.Writer) error {
	since := served.stopped
	if since.IsZero() {
		since = time.Now()
	}
	budget := stopBudget
	if host == nil {
		budget = userStopBudget
	}
	ctx, cancel := context.WithDeadline(context.Background(), since.Add(budget))
	defer cancel()
	err := finishContext(ctx, m, job, host, stderr)
	failed := err
	if serving := served.all(); !runtime.IsCancellation(serving) {
		failed = errors.Join(serving, err)
	}
	// Recorded only now: the system log closed with the system units.
	failed = errors.Join(failed, host.TakeStopReports())
	noteStopFailure(baseDir, failed)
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
