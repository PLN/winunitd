//lint:file-ignore SA4023 Non-Windows native API stubs always return errors; shared callers must check Windows results.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"

	"github.com/PLN/winunitd/internal/journal"
	"github.com/PLN/winunitd/internal/manager"
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/winevt"
)

// Tests replace these only inside their test-binary subprocesses. Production
// has no environment or command-line override for an endpoint or for its rights.
var (
	listenUserPipe        = protocol.ListenUserPipe
	administratorsEnabled = runtime.AdministratorsEnabled
)

// Tests replace it like listenUserPipe: they cannot create SYSTEM's event.
var userStopRequested = runtime.UserStopRequested

// protectUser fills in the rights of a manager started for level and decides
// whether it is protected: only SYSTEM and processes with Administrators enabled
// may then control it, as it runs with rights that limited processes of the same
// account lack. The session level never is; it is what it was before levels. A
// protected manager needs a data directory those processes cannot change. An
// error means that this process must not write to baseDir.
func protectUser(level *manager.UserLevel, baseDir string) (protected bool, err error) {
	if level == nil {
		return false, nil
	}
	if level.FullRights, err = administratorsEnabled(); err != nil {
		return false, fmt.Errorf("rights of this user manager: %w", err)
	}
	if level.Level == protocol.LevelSession {
		return false, nil
	}
	if !level.FullRights && level.Level == protocol.LevelSessionAdmin {
		return false, errors.New("level session-admin needs a token with Administrators enabled")
	}
	// A relative path would name another directory once the manager has changed
	// its working directory, and without one these levels would use the store of
	// the session level.
	if !filepath.IsAbs(baseDir) {
		return false, fmt.Errorf("level %s needs an absolute --base-dir, not %q", level.Level, baseDir)
	}
	if !level.FullRights {
		return false, nil
	}
	if err := runtime.CheckProtectedDir(baseDir); err != nil {
		return false, fmt.Errorf("unsafe data directory for level %s: %w", level.Level, err)
	}
	return true, nil
}

// serveUser runs this process as a per-user manager for sid (same binary,
// not an SCM service). Units load from the units directory in baseDir, by default
// %LOCALAPPDATA%\winunitd\units\. level is nil for a manager without a level.
func serveUser(ctx context.Context, sid, baseDir string, level *manager.UserLevel, stderr io.Writer) (serveErr error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// First of all: every later failure is recorded in the data directory.
	protected, err := protectUser(level, baseDir)
	if err != nil {
		noteStartupFailure("", nil, err)
		return err
	}
	if protected {
		journal.ProtectFiles()
	}
	if !protocol.ValidSID(sid) {
		err := fmt.Errorf("invalid SID %q", sid)
		noteStartupFailure(baseDir, nil, err)
		return err
	}

	info, err := runtime.CurrentUserInfo()
	if err != nil {
		err = fmt.Errorf("user manager identity: %w", err)
		noteStartupFailure(baseDir, nil, err)
		return err
	}
	if info.SID != sid {
		err = fmt.Errorf("user manager SID mismatch: running as %s, want %s", info.SID, sid)
		noteStartupFailure(baseDir, nil, err)
		return err
	}
	if err := runtime.ApplyUserEnv(info); err != nil {
		fmt.Fprintf(stderr, "winunitd: apply user env: %v\n", err)
	}
	if err := runtime.SetHeadlessUserWorkingDirectory(info.Profile); err != nil {
		err = fmt.Errorf("headless user working directory: %w", err)
		noteStartupFailure(baseDir, nil, err)
		return err
	}
	if baseDir == "" {
		baseDir = manager.DefaultUserBaseDir()
	}
	if err := runtime.EnsureDataDirs(baseDir); err != nil {
		noteStartupFailure(baseDir, nil, err)
		return err
	}

	stopRequested, stopEventErr := userStopRequested()
	go func() {
		select {
		case <-stopRequested:
			cancel()
		case <-ctx.Done():
		}
	}()

	previousCrash, crashFileErr := journal.ArmCrashFile(baseDir)

	job, err := runtime.OpenDaemonJob()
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
		err = errors.Join(fmt.Errorf("assign user manager job: %w", err), closeErr)
		noteStartupFailure(baseDir, nil, err)
		return err
	}

	m, err := manager.New(manager.Config{
		BaseDir:         baseDir,
		Daemon:          job,
		UserScope:       true,
		Level:           level,
		NotifySID:       sid,
		DaemonEventEmit: winevt.Emit,
		PreviousCrash:   previousCrash,
		HasInteractiveSession: func() bool {
			return runtime.SIDHasInteractiveSession(sid)
		},
	})
	if err != nil {
		closeErr := job.Close()
		if closeErr == nil {
			daemonJob = nil
		}
		err = errors.Join(err, closeErr)
		noteStartupFailure(baseDir, nil, err)
		return err
	}
	var served serveResult
	defer func() { cancel(); serveErr = errors.Join(serveErr, finish(baseDir, served, m, job, nil, stderr)) }()

	rel, loadErr := m.Reload()
	noteCrashFile(m, stderr, crashFileErr)
	if stopEventErr != nil {
		reason := "winunitd cannot ask this user manager to stop and will terminate it: " + stopEventErr.Error()
		fmt.Fprintf(stderr, "winunitd: %s\n", reason)
		m.RecordDaemonEvent(journal.DaemonEvent{Code: journal.DaemonEventConfigurationWarning, Reason: reason})
	}
	if loadErr != nil {
		fmt.Fprintf(stderr, "winunitd: load units: %v; control remains available for repair\n", loadErr)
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

	pipe, auth := protocol.UserPipeName(sid), protocol.UserAuthorizer(sid)
	if level != nil {
		pipe = protocol.UserLevelPipeName(sid, level.Level)
	}
	if protected {
		auth = protocol.DefaultAuthorizer()
	}
	lis, err := listenUserPipe(pipe, sid, protected)
	if err != nil {
		err = fmt.Errorf("listen: %w", err)
		noteStartupFailure(baseDir, m, err)
		return err
	}
	fmt.Fprintf(stderr, "winunitd: user manager %s loaded %d units, listening on %s\n", sid, rel.Loaded, lis.Addr())

	serve := func(ctx context.Context, lis net.Listener) error { return protocol.Serve(ctx, lis, m, auth) }
	oldNameTried := make(chan struct{})
	endpoints := []func(context.Context) error{func(ctx context.Context) error { return serve(ctx, lis) }}
	if level != nil {
		if mayTake := mayTakeOldName(level.Level, manager.DefaultBaseDir(), sid); mayTake != nil {
			old := oldName{mayTake: mayTake, serve: serve, tried: oldNameTried,
				listen: func() (net.Listener, error) { return listenUserPipe(protocol.UserPipeName(sid), sid, protected) },
				report: func(reason string) {
					fmt.Fprintf(stderr, "winunitd: %s\n", reason)
					m.RecordDaemonEvent(journal.DaemonEvent{Code: journal.DaemonEventConfigurationWarning, Reason: reason})
				},
			}
			endpoints = append(endpoints, old.run)
		} else {
			close(oldNameTried)
		}
	} else {
		close(oldNameTried)
	}
	serving := make(chan serveResult, 1)
	go func() {
		result := serveEndpoints(ctx, nil, endpoints...)
		cancel() // listener failure also cancels unfinished boot work
		serving <- result
	}()
	// A boot workload may call its manager by the old name.
	<-oldNameTried
	// As in the SYSTEM manager, pending readiness must not hide status/stop
	// or prevent a boot workload from consulting its own control endpoint.
	stopping := false
	select {
	case <-stopRequested: // already while this manager was starting
		cancel()
		stopping = true
	default:
	}
	if loadErr == nil && !stopping {
		if _, err := m.Boot(ctx); err != nil {
			fmt.Fprintf(stderr, "winunitd: start %s: %v\n", manager.DefaultTarget, err)
		}
		if err := m.SyncGraphicalSession(ctx); err != nil {
			fmt.Fprintf(stderr, "winunitd: %s: %v\n", manager.GraphicalSessionTarget, err)
		}
	}

	ch := make(chan runtime.SessionChange, 32)
	go runtime.WatchSessions(ctx, nil, ch)
	go m.WatchGraphicalSession(ctx, ch)

	served = <-serving
	return served.all()
}
