//go:build windows

package runtime

import (
	"context"
	"fmt"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// RunningAsService reports whether this process was started by SCM.
func RunningAsService() (bool, error) {
	return svc.IsWindowsService()
}

func serviceConfig() mgr.Config {
	return mgr.Config{
		DisplayName:      DisplayName,
		Description:      "Declarative Windows unit manager and process supervisor.",
		StartType:        mgr.StartAutomatic,
		DelayedAutoStart: false,
		// ServiceStartName empty → LocalSystem (DESIGN.md §49).
	}
}

func recoveryActions() []mgr.RecoveryAction {
	a := mgr.RecoveryAction{Type: mgr.ServiceRestart, Delay: RecoveryDelay}
	out := make([]mgr.RecoveryAction, RecoveryActionCount)
	for i := range out {
		out[i] = a
	}
	return out
}

func imagePath(exe, baseDir string) string {
	return syscall.EscapeArg(exe) + " " + syscall.EscapeArg("--base-dir") + " " + syscall.EscapeArg(baseDir)
}

func setPreshutdownTimeout(s *mgr.Service, d time.Duration) error {
	info := struct{ PreshutdownTimeout uint32 }{
		PreshutdownTimeout: uint32(d / time.Millisecond),
	}
	return windows.ChangeServiceConfig2(s.Handle, windows.SERVICE_CONFIG_PRESHUTDOWN_INFO, (*byte)(unsafe.Pointer(&info)))
}

// ApplyServicePolicy gives manual and MSI registrations the same boot/recovery
// policy. The caller owns registration identity validation and rollback.
func ApplyServicePolicy(s *mgr.Service) error {
	cfg, err := s.Config()
	if err != nil {
		return fmt.Errorf("read startup policy: %w", err)
	}
	cfg.StartType, cfg.DelayedAutoStart = mgr.StartAutomatic, false
	if err := s.UpdateConfig(cfg); err != nil {
		return fmt.Errorf("set automatic startup: %w", err)
	}
	if err := s.SetRecoveryActions(recoveryActions(), RecoveryResetPeriodNever); err != nil {
		return fmt.Errorf("set recovery actions: %w", err)
	}
	if err := s.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		return fmt.Errorf("set recovery on non-crash failures: %w", err)
	}
	if err := setPreshutdownTimeout(s, PreshutdownTimeout); err != nil {
		return fmt.Errorf("set preshutdown timeout: %w", err)
	}
	return nil
}

// Install registers winunitd with SCM: Automatic, LocalSystem,
// restart on failure, and preshutdown notification (DESIGN.md §42, §49, §67).
func Install(exePath, baseDir string) error {
	if exePath == "" {
		return fmt.Errorf("executable path required")
	}
	if baseDir == "" {
		return fmt.Errorf("base directory required")
	}
	if err := EnsureDataDirs(baseDir); err != nil {
		return err
	}

	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect to SCM: %w", err)
	}
	defer m.Disconnect()

	cfg := serviceConfig()
	created := false
	s, err := m.OpenService(ServiceName)
	if err == nil {
		cfg.BinaryPathName = imagePath(exePath, baseDir)
		if err := s.UpdateConfig(cfg); err != nil {
			s.Close()
			return fmt.Errorf("update service: %w", err)
		}
	} else {
		s, err = m.CreateService(ServiceName, exePath, cfg, "--base-dir", baseDir)
		if err != nil {
			return fmt.Errorf("create service: %w", err)
		}
		created = true
	}
	defer s.Close()

	if err := ApplyServicePolicy(s); err != nil {
		if created {
			_ = s.Delete()
		}
		return err
	}

	st, err := s.Query()
	if err != nil {
		return fmt.Errorf("query service: %w", err)
	}
	if st.State == svc.Stopped {
		if err := s.Start(); err != nil {
			return fmt.Errorf("start service: %w", err)
		}
	}
	return nil
}

// Uninstall requests an ordered stop (if running) and removes the winunitd
// service. PATH and Event Log provider are not touched.
func Uninstall() error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect to SCM: %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(ServiceName)
	if err != nil {
		return fmt.Errorf("service %s is not installed", ServiceName)
	}
	defer s.Close()
	if err := stopService(s); err != nil {
		return err
	}
	if err := s.Delete(); err != nil {
		return fmt.Errorf("delete service: %w", err)
	}
	return nil
}

func stopService(s *mgr.Service) error {
	st, err := s.Query()
	if err != nil {
		return fmt.Errorf("query service: %w", err)
	}
	if st.State == svc.Stopped {
		return nil
	}
	if _, err := s.Control(svc.Stop); err != nil {
		st, qerr := s.Query()
		if qerr == nil && st.State == svc.Stopped {
			return nil
		}
		return fmt.Errorf("stop service: %w", err)
	}
	deadline := time.Now().Add(PreshutdownTimeout)
	for time.Now().Before(deadline) {
		st, err = s.Query()
		if err != nil {
			return fmt.Errorf("query service: %w", err)
		}
		if st.State == svc.Stopped {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("service %s did not stop within %s", ServiceName, PreshutdownTimeout)
}

const acceptedControls = svc.AcceptStop | svc.AcceptShutdown | svc.AcceptPreShutdown | svc.AcceptSessionChange | svc.AcceptPowerEvent | svc.Accepted(ServiceAcceptTimeChange)

func isStopCmd(cmd svc.Cmd) bool {
	switch cmd {
	case svc.Stop, svc.Shutdown, svc.PreShutdown:
		return true
	default:
		return false
	}
}

type host struct {
	run       func(ctx context.Context) error
	runReady  func(ctx context.Context, ready func()) error
	onSession func()
	onClock   func()
}

func (h *host) Execute(args []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	current := svc.Status{State: svc.StartPending, WaitHint: 30000, CheckPoint: 1}
	changes <- current

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errc := make(chan error, 1)
	ready := make(chan struct{})
	var readyOnce sync.Once
	markReady := func() { readyOnce.Do(func() { close(ready) }) }
	go func() {
		if h.runReady != nil {
			errc <- h.runReady(ctx, markReady)
		} else {
			markReady()
			errc <- h.run(ctx)
		}
	}()
	readyEvent := (<-chan struct{})(ready)
	startupTick := time.NewTicker(startPendingTick)
	defer startupTick.Stop()
	startupEvent := startupTick.C

	for {
		select {
		case <-readyEvent:
			readyEvent = nil
			startupTick.Stop()
			startupEvent = nil
			current = svc.Status{State: svc.Running, Accepts: acceptedControls}
			changes <- current
			overlayTimeChangeAccept(current)
		case <-startupEvent:
			current.CheckPoint++
			changes <- current
		case err := <-errc:
			if h.runReady != nil {
				select {
				case <-ready:
				default:
					return true, 1 // initialization ended without becoming ready
				}
			}
			if err != nil && !IsCancellation(err) {
				return true, 1
			}
			return false, 0
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- current
				if current.State == svc.Running {
					overlayTimeChangeAccept(current)
				}
			case svc.SessionChange:
				// EventData, which names the session, is not read: Windows
				// may have reused that memory, because x/sys returned from
				// the control handler before this runs (golang/go#65832).
				if h.onSession != nil {
					h.onSession()
				}
			default:
				if IsClockChangeControl(uint32(c.Cmd), c.EventType) {
					if h.onClock != nil {
						h.onClock()
					}
					continue
				}
				if isStopCmd(c.Cmd) {
					// Cancel the host. serve() then runs ordered unit stop
					// and closes the daemon Job Object (DESIGN.md §42).
					current = svc.Status{State: svc.StopPending, WaitHint: uint32(StopPendingWaitHint / time.Millisecond), CheckPoint: 1}
					changes <- current
					cancel()
					tick := stopPendingTick
					if tick <= 0 {
						tick = time.Second
					}
					ticker := time.NewTicker(tick)
					defer ticker.Stop()
					for {
						select {
						case err := <-errc:
							// SCM runs the recovery action for any failure
							// exit, also one while Windows shuts down. The
							// manager it would start again then can only delay
							// the shutdown; the next boot starts it anyway. The
							// failure itself is in the daemon log.
							if err != nil && !IsCancellation(err) && c.Cmd == svc.Stop {
								return true, 1
							}
							return false, 0
						case <-ticker.C:
							current.CheckPoint++
							changes <- current
						case req, ok := <-r:
							// Windows waits for whoever sends a control until
							// it is taken. Only a question needs an answer.
							if !ok {
								r = nil
							} else if req.Cmd == svc.Interrogate {
								changes <- current
							}
						}
					}
				}
			}
		}
	}
}

// RunHost runs run as the winunitd Windows Service. ctx is cancelled on
// SERVICE_CONTROL_STOP, SHUTDOWN, and PRESHUTDOWN.
func RunHost(run func(ctx context.Context) error) error {
	return RunHostNotify(run, nil, nil)
}

// RunHostNotify is RunHost plus SESSIONCHANGE callbacks (wake WatchSessions;
// user managers start on first logon) and TIMECHANGE / POWEREVENT (resume)
// callbacks so calendar timers recompute (DESIGN.md §18).
func RunHostNotify(run func(ctx context.Context) error, onSession func(), onClock func()) error {
	if run == nil {
		return fmt.Errorf("nil service run function")
	}
	return svc.Run(ServiceName, &host{run: run, onSession: onSession, onClock: onClock})
}

// RunHostReady reports Running only after run signals listener/coordinator
// initialization. Workload activation need not finish before that signal.
func RunHostReady(run func(context.Context, func()) error, onSession func(), onClock func()) error {
	if run == nil {
		return fmt.Errorf("nil service run function")
	}
	return svc.Run(ServiceName, &host{runReady: run, onSession: onSession, onClock: onClock})
}

func overlayTimeChangeAccept(st svc.Status) {
	// golang.org/x/sys/windows/svc updateStatus does not map
	// SERVICE_ACCEPT_TIMECHANGE (0x200). Re-apply it on the status
	// handle after each SetServiceStatus so SCM will deliver TIMECHANGE.
	h := svc.StatusHandle()
	if h == 0 {
		return
	}
	time.Sleep(5 * time.Millisecond)
	var ss windows.SERVICE_STATUS
	ss.ServiceType = windows.SERVICE_WIN32_OWN_PROCESS
	ss.CurrentState = uint32(st.State)
	ss.ControlsAccepted = uint32(st.Accepts) | ServiceAcceptTimeChange
	ss.CheckPoint = st.CheckPoint
	ss.WaitHint = st.WaitHint
	_ = windows.SetServiceStatus(h, &ss)
}

// stopPendingTick is how often the SCM host increments CheckPoint while
// waiting for ordered stop. Tests on Windows shorten this.
var stopPendingTick = 2 * time.Second

// startPendingTick refreshes SCM progress while listener initialization runs.
var startPendingTick = 2 * time.Second
