//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"
	"unsafe"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/servicing"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	serviceStateVersion  = 1
	maxServiceStateBytes = 64 * 1024
)

// savedServiceState is one MSI transaction. MSI owns file rollback; this
// record owns the prior SCM configuration and whether the service was running.
type savedServiceState struct {
	Version     int
	Transaction string
	Running     bool
	Policy      savedPolicy
	// LevelsAside tells rollback to set the stores of user levels aside.
	LevelsAside bool
}

func serviceTransaction(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("invalid service transaction arguments")
	}
	op := args[0]
	switch op {
	case "service-prepare":
		if len(args) != 7 || !validServiceToken(args[3]) {
			return fmt.Errorf("invalid service transaction arguments")
		}
	case "service-rollback", "service-complete", "service-commit":
		if len(args) != 4 || !validServiceToken(args[3]) {
			return fmt.Errorf("invalid service transaction arguments")
		}
	default:
		return fmt.Errorf("unknown service operation")
	}
	token := args[3]
	statePath, err := serviceStatePath(token)
	if err != nil {
		return err
	}
	if op != "service-prepare" {
		saved, err := readServiceState(statePath, token)
		if errors.Is(err, os.ErrNotExist) && op != "service-complete" {
			return nil // Prepare may not have run before rollback.
		}
		if err != nil {
			return err
		}
		if err := requireStandardDirs(args[1], args[2]); err != nil {
			return err
		}
		if op == "service-complete" {
			return completeService(saved)
		}
		if op == "service-rollback" {
			_, dataDir, err := standardProductDirs()
			if err != nil {
				return err
			}
			if err := rollbackService(saved, dataDir); err != nil {
				return err
			}
		}
		err = os.Remove(statePath)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	mode, err := preflightMode(args[4], args[5], args[6])
	if err != nil {
		return err
	}
	if err := requireStandardDirs(args[1], args[2]); err != nil {
		return err
	}
	installDir, dataDir, err := standardProductDirs()
	if err != nil {
		return err
	}
	// Conflict and unsafe-directory checks run before quiesce, stop, or
	// service registration changes. CreateFolders and StartServices are
	// later in the MSI sequence.
	if err := preflightProduct(installDir, dataDir, mode); err != nil {
		return err
	}
	// The helper's identity stands for the payload's only because packaging
	// builds both from one clean tree with one release value and verifies
	// the produced binaries agree (tools/package-identity).
	if err := floorPreflight(mode, dataDir, servicing.Running()); err != nil {
		return err
	}
	return prepareService(statePath, token, installDir, dataDir, mode, args[5])
}

func standardProductDirs() (installDir, dataDir string, err error) {
	programFiles, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFilesX64, 0)
	if err != nil {
		return "", "", err
	}
	programData, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return "", "", err
	}
	return filepath.Join(programFiles, "winunitd"), filepath.Join(programData, "winunitd"), nil
}

func requireStandardDirs(installArg, dataArg string) error {
	installDir, dataDir, err := standardProductDirs()
	if err != nil {
		return err
	}
	if !strings.EqualFold(filepath.Clean(installArg), installDir) || !strings.EqualFold(filepath.Clean(dataArg), dataDir) {
		return fmt.Errorf("product servicing requires the standard Program Files and ProgramData directories")
	}
	return nil
}

func serviceStatePath(token string) (string, error) {
	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFilesX64, 0)
	if err != nil {
		return "", err
	}
	// The state file sits in Program Files, outside the product directory,
	// so old-product removal cannot delete the record rollback still needs.
	// The parent ACL limits writers to SYSTEM and Administrators; the file
	// descriptor below tightens that again.
	return filepath.Join(base, "winunitd-service-"+token+".json"), nil
}

func prepareService(statePath, token, installDir, dataDir, mode, upgrade string) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(runtime.ServiceName)
	saved := savedServiceState{Version: serviceStateVersion, Transaction: token}
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		if saved.LevelsAside, err = rollbackSetsLevelsAside(installDir, dataDir); err != nil {
			return err
		}
		if err := writeServiceState(statePath, saved); err != nil {
			return err
		}
		return abortIfPayloadBusy(installDir)
	}
	if err != nil {
		return err
	}
	defer s.Close()
	cfg, err := s.Config()
	if err != nil {
		return err
	}
	// Re-check immediately before stop so a service that appeared after the
	// first read is still refused when it is not this package.
	if err := classifyService(mode, factsFromConfig(cfg), installDir, dataDir); err != nil {
		return err
	}
	st, err := s.Query()
	if err != nil {
		return err
	}
	quiesce, err := planServiceStop(serviceStateName(st.State))
	if err != nil {
		return err
	}
	// A legacy manager refuses its own shutdown ExecStop. Decline while
	// nothing is recorded, quiesced or stopped, so rollback has no service
	// state to restore and does not restart the manager.
	if release := legacyStopRelease(mode, upgrade); quiesce && release != "" {
		if err := legacyStopPreflight(context.Background(), release, dataDir); err != nil {
			return err
		}
	}
	if saved.LevelsAside, err = rollbackSetsLevelsAside(installDir, dataDir); err != nil {
		return err
	}
	saved.Running = st.State == svc.Running
	saved.Policy.Version = 1
	saved.Policy.Transaction = token
	if err := capturePolicy(s, &saved.Policy); err != nil {
		return err
	}
	// Persist before quiesce or stop so a failed stop can restore this state.
	if err := writeServiceState(statePath, saved); err != nil {
		return err
	}
	if quiesce {
		if err := quiesceManager(context.Background()); err != nil {
			return err
		}
		st, err = s.Query()
		if err != nil {
			return err
		}
	}
	if err := stopForReplacement(s, st); err != nil {
		return err
	}
	return abortIfPayloadBusy(installDir)
}

func abortIfPayloadBusy(installDir string) error {
	locked, err := lockedPayloads(installDir)
	if err != nil {
		return err
	}
	return replacementBlocked(false, locked)
}

func localSystemAccount(name string) bool {
	return strings.EqualFold(name, "LocalSystem") || strings.EqualFold(name, `NT AUTHORITY\SYSTEM`)
}

func serviceStateName(state svc.State) string {
	switch state {
	case svc.Running:
		return "running"
	case svc.Stopped:
		return "stopped"
	default:
		return "transition"
	}
}

func quiesceManager(ctx context.Context) error {
	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	conn, err := protocol.DialMaintenance(dialCtx)
	cancel()
	if err != nil {
		return fmt.Errorf("abort replacement: maintenance endpoint unavailable: %w", err)
	}
	defer conn.Close()
	// Read deadlines on the maintenance pipe are cleared while the handler
	// runs. Bound this side so a stuck manager cannot hold the transaction
	// open past the quiesce budget.
	if err := conn.SetDeadline(time.Now().Add(quiesceBudget + 15*time.Second)); err != nil {
		return fmt.Errorf("abort replacement: maintenance did not quiesce: %w", err)
	}
	result, err := protocol.NewClient(conn).Maintenance(ctx, protocol.MaintenanceParams{
		TimeoutMS: int64(quiesceBudget / time.Millisecond),
	})
	state := ""
	if result != nil {
		state = result.State
	}
	return requireQuiesced(state, err)
}

func stopForReplacement(s *mgr.Service, st svc.Status) error {
	deadline := time.Now().Add(serviceStopBudget)
	pid := st.ProcessId
	if st.State != svc.Stopped {
		if _, err := s.Control(svc.Stop); err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
			cur, qerr := s.Query()
			if qerr != nil || cur.State != svc.Stopped {
				return fmt.Errorf("abort replacement: stop failed: %w", err)
			}
		}
		if err := waitServiceState(s, svc.Stopped, deadline); err != nil {
			return fmt.Errorf("abort replacement: stop exceeded %s", serviceStopBudget)
		}
	}
	if err := waitProcessExit(pid, deadline); err != nil {
		return err
	}
	// SCM can report the old process id briefly after the process has exited.
	clearBy := deadline
	if time.Until(clearBy) < 5*time.Second {
		clearBy = time.Now().Add(5 * time.Second)
	}
	for {
		cur, err := s.Query()
		if err != nil {
			return err
		}
		if cur.State == svc.Stopped && cur.ProcessId == 0 {
			return nil
		}
		if !time.Now().Before(clearBy) {
			return replacementBlocked(true, nil)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func waitProcessExit(pid uint32, deadline time.Time) error {
	if pid == 0 {
		return nil
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	if err != nil {
		// The id is already gone. A live id that cannot be opened still aborts.
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return nil
		}
		return fmt.Errorf("abort replacement: cannot confirm service process exit: %w", err)
	}
	defer windows.CloseHandle(handle)
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return replacementBlocked(true, nil)
	}
	result, err := windows.WaitForSingleObject(handle, uint32(remaining/time.Millisecond))
	if err != nil {
		return err
	}
	if result != windows.WAIT_OBJECT_0 {
		return replacementBlocked(true, nil)
	}
	return nil
}

func waitServiceState(s *mgr.Service, want svc.State, deadline time.Time) error {
	for time.Now().Before(deadline) {
		st, err := s.Query()
		if err != nil {
			return err
		}
		if st.State == want {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("service state deadline expired")
}

func lockedPayloads(installDir string) ([]string, error) {
	var locked []string
	for _, name := range []string{"winunitd.exe", "winunitd-helper.exe", "winctl.exe", "winunit-notify.exe"} {
		inUse, err := payloadInUse(filepath.Join(installDir, "bin", name))
		if err != nil {
			return nil, err
		}
		if inUse {
			locked = append(locked, name)
		}
	}
	return locked, nil
}

// payloadInUse is true when an exclusive open fails because another handle
// still has the file. A missing file is not in use.
func payloadInUse(path string) (bool, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	attrs, err := windows.GetFileAttributes(name)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return false, fmt.Errorf("abort replacement: payload is not an ordinary file")
	}
	// Share mode 0 asks for no concurrent readers or writers.
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, windows.CloseHandle(handle)
}

// firstLevelsRelease is the first release whose user managers have levels, as
// the high half of a file version.
const firstLevelsRelease = 0<<16 | 7

// rollbackSetsLevelsAside decides before anything changes whether a rollback
// of this transaction sets the stores of user levels aside: it does when it
// returns to a release without levels. Where no installed manager tells its
// release, stores that are already there belong to an earlier installation, or
// to a damaged one, and stay.
func rollbackSetsLevelsAside(installDir, dataDir string) (bool, error) {
	version, err := installedFileVersion(filepath.Join(installDir, "bin", "winunitd.exe"))
	if err != nil {
		return false, fmt.Errorf("version of the installed manager: %w", err)
	}
	if version != 0 {
		return version < firstLevelsRelease, nil
	}
	for _, name := range []string{runtime.UpgradeListName, runtime.UserStoresDir} {
		if _, err := os.Lstat(filepath.Join(dataDir, name)); err == nil {
			return false, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return true, nil
}

// installedFileVersion is the high half of the file version of exe, or zero
// when there is no such file or it has no version.
func installedFileVersion(exe string) (uint32, error) {
	size, err := windows.GetFileVersionInfoSize(exe, nil)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) ||
		errors.Is(err, windows.ERROR_RESOURCE_TYPE_NOT_FOUND) || errors.Is(err, windows.ERROR_RESOURCE_DATA_NOT_FOUND) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	block := make([]byte, size)
	if err := windows.GetFileVersionInfo(exe, 0, size, unsafe.Pointer(&block[0])); err != nil {
		return 0, err
	}
	var info *windows.VS_FIXEDFILEINFO
	if err := windows.VerQueryValue(unsafe.Pointer(&block[0]), `\`, unsafe.Pointer(&info), &size); err != nil {
		return 0, err
	}
	version := info.FileVersionMS
	goruntime.KeepAlive(block) // info points into it
	return version, nil
}

// rollbackService runs after MSI restored the files and the registration.
func rollbackService(saved savedServiceState, dataDir string) error {
	setAside := func() error {
		if !saved.LevelsAside {
			return nil
		}
		if err := runtime.SetUserStoresAside(dataDir, "rolled-back-"+saved.Transaction); err != nil {
			return fmt.Errorf("set the stores of user levels aside: %w", err)
		}
		return nil
	}
	if !saved.Policy.Exists {
		return setAside() // no service was installed before
	}
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(runtime.ServiceName)
	if err != nil {
		return err
	}
	defer s.Close()
	// Stop whatever MSI restarted before rewriting the saved policy, then
	// return the service to the running state captured before replacement.
	if err := ensureStopped(s); err != nil {
		return err
	}
	// Stores that cannot be set aside do not keep the old service from running.
	return errors.Join(setAside(), restoreService(s, saved))
}

func restoreService(s *mgr.Service, saved savedServiceState) error {
	if err := restorePolicy(s, saved.Policy); err != nil {
		return err
	}
	if !saved.Running {
		st, err := s.Query()
		if err != nil {
			return err
		}
		if st.State != svc.Stopped {
			return fmt.Errorf("rollback did not restore stopped state")
		}
		return nil
	}
	if err := s.Start(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
		return err
	}
	if err := waitServiceState(s, svc.Running, time.Now().Add(serviceStopBudget)); err != nil {
		return fmt.Errorf("rollback did not restore running state: %w", err)
	}
	return nil
}

// completeService restores a manager stopped by installed-package maintenance
// when no component was reinstalled, so MSI's StartServices did not start it.
// Keep the snapshot for rollback until commit; successful maintenance must not
// restore the previous service policy or start a previously stopped service.
func completeService(saved savedServiceState) error {
	if !saved.Policy.Exists || !saved.Running {
		return nil
	}
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(runtime.ServiceName)
	if err != nil {
		return err
	}
	defer s.Close()
	st, err := s.Query()
	if err != nil {
		return err
	}
	switch st.State {
	case svc.Running:
		return nil
	case svc.Stopped:
		if err := s.Start(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
			return err
		}
	case svc.StartPending:
		// MSI may have started it; wait without issuing a second start.
	default:
		return fmt.Errorf("maintenance cannot restore running state: service is in transition")
	}
	if err := waitServiceState(s, svc.Running, time.Now().Add(serviceStopBudget)); err != nil {
		return fmt.Errorf("maintenance did not restore running state: %w", err)
	}
	return nil
}

func ensureStopped(s *mgr.Service) error {
	st, err := s.Query()
	if err != nil {
		return err
	}
	if st.State == svc.Stopped && st.ProcessId == 0 {
		return nil
	}
	deadline := time.Now().Add(serviceStopBudget)
	if st.State != svc.Stopped {
		if _, err := s.Control(svc.Stop); err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
			cur, qerr := s.Query()
			if qerr != nil || cur.State != svc.Stopped {
				return err
			}
		}
		if err := waitServiceState(s, svc.Stopped, deadline); err != nil {
			return fmt.Errorf("rollback stop exceeded %s", serviceStopBudget)
		}
	}
	cur, err := s.Query()
	if err != nil {
		return err
	}
	return waitProcessExit(cur.ProcessId, deadline)
}

func writeServiceState(path string, saved savedServiceState) error {
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	if len(data) > maxServiceStateBytes || len(saved.Policy.Actions) > 64 {
		return fmt.Errorf("existing service configuration exceeds rollback bounds")
	}
	f, err := createPolicyState(path)
	if err != nil {
		return fmt.Errorf("create exclusive service state: %w", err)
	}
	_, writeErr := f.Write(data)
	return errors.Join(writeErr, f.Sync(), f.Close())
}

func readServiceState(path, token string) (savedServiceState, error) {
	var saved savedServiceState
	info, err := os.Lstat(path)
	if err != nil {
		return saved, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxServiceStateBytes {
		return saved, fmt.Errorf("invalid service state file")
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return saved, err
	}
	if err := protectedSecurity(sd); err != nil {
		return saved, err
	}
	f, err := os.Open(path)
	if err != nil {
		return saved, err
	}
	data, readErr := io.ReadAll(io.LimitReader(f, maxServiceStateBytes+1))
	if err := errors.Join(readErr, f.Close()); err != nil {
		return saved, err
	}
	if len(data) > maxServiceStateBytes {
		return saved, fmt.Errorf("service state exceeds limit")
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		return saved, err
	}
	if saved.Version != serviceStateVersion || saved.Transaction != token || len(saved.Policy.Actions) > 64 {
		return saved, fmt.Errorf("service state identity or version mismatch")
	}
	return saved, nil
}
