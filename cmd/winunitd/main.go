//lint:file-ignore SA4023 Non-Windows native API stubs always return errors; shared callers must check Windows results.

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"

	"github.com/PLN/winunitd/internal/manager"
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/version"
)

const usage = `winunitd — Windows unit manager daemon

Usage:
  winunitd [--version]
  winunitd [--base-dir DIR]
  winunitd --user-manager SID [--base-dir DIR]
  winunitd --user-manager SID --level LEVEL --base-dir DIR
           [--instance ID] [--logon LOGON] [--logon-session N]
  winunitd install [--base-dir DIR]
  winunitd uninstall
  winunitd floor show|check|set|clear [--base-dir DIR]   (see winunitd floor --help)

Runs as the Windows Service "winunitd" (DisplayName: WinUnit Manager) when
started by SCM: LocalSystem, Automatic, restart on failure.
Preshutdown is accepted and used for ordered stop (DESIGN.md §42).

Console mode (no SCM) is used for tests and local runs. --base-dir still
applies. A daemon-level Job Object enforces strict ownership: if this
process dies, assigned children die with it (DESIGN.md §66). Each started
unit gets its own nested Job Object; winctl start CreateProcess's ExecStart
into that job. On start (SCM or console) the daemon starts default.target,
which Wants=timers.target (enabled timers arm) and pulls in enabled
Wants=/Requires= only. Timers are scheduled internally (OnBootSec since
machine boot, OnStartupSec since this process). Calendar timers recompute
on SCM SERVICE_CONTROL_TIMECHANGE and POWEREVENT (PBT_APMRESUMEAUTOMATIC).
Console mode has no message window; a 30s poll is the fallback.

The system manager launches winunitd --user-manager <SID> (same binary, not
an SCM service) for each level that an account may have, each with its own
units. session runs from the first sign-in to the last sign-out, on the
token of that session, when user-admission.json admits the account.
session-admin does the same with Administrators enabled, when
user-levels.json allows it. background runs from boot without a session for
an account that lingers (C:\ProgramData\winunitd\linger\<SID>), via S4U
(optional named CredMan/LSA URI on the linger record if S4U cannot get
network creds; never a password in a unit file, env, or path); when that
logon fails it can use the account's sign-in until the sign-out. If a token
cannot be obtained, that manager is not started (fail closed).

session loads its units from %LOCALAPPDATA%\winunitd\units\, or from
%LOCALAPPDATA%\winunitd-session\units\ for an account that lingered at the
upgrade to 0.7.0; the other levels from
C:\ProgramData\winunitd\users\<SID>\<LEVEL>\units\. Each level is
controlled on \\.\pipe\winunitd\user\<SID>\<LEVEL>\control.
\\.\pipe\winunitd\user\<SID>\control reaches background, or session when
the account may not have background. A sign-out stops the managers of that
session in order; background stays. System list-units does not show user
units. RequiresInteractiveSession=yes skips a unit when no suitable
interactive session exists. The user manager watches WTS for its SID and
starts builtin graphical-session.target while that SID has a suitable
interactive session; the target is Inactive when none (linger-without-session
does not activate it).

enable-linger / disable-linger are administrator verbs on the system
pipe (not winctl --user).

On SCM stop, preshutdown, or console SIGINT, units stop in reverse
After=/Before= order (shutdown.target as the stop root), then the daemon
Job Object is closed so children cannot outlive winunitd.exe.

System manager listens on \\.\pipe\winunitd\control (LocalSystem and
Administrators only).

Flags:
  --base-dir DIR         Data directory (units\, enabled\, journal\, runtime\, linger\, daemon\).
                         Default: %ProgramData%\winunitd (system) or
                         %LOCALAPPDATA%\winunitd (user manager)
  --user-manager SID     Run as the per-user manager for SID (not an SCM service)
  --level LEVEL          Level of the user manager: background, session or session-admin.
                         It then listens on \\.\pipe\winunitd\user\<SID>\<LEVEL>\control.
                         background and session-admin with Administrators enabled admit
                         only SYSTEM and elevated processes, and refuse a --base-dir that
                         others can change
  --instance ID          With --level: what status reports as this start of the manager
  --logon LOGON          With --level: the logon it runs on, s4u or session
  --logon-session N      With --level: the session of that logon
  -h, --help             Show this help
  --version              Print the binary version and exit
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// levelFlags adds the flags that describe a level of a user manager to fs. After
// parsing, the returned function gives that level, or nil when none was named.
func levelFlags(fs *flag.FlagSet) func(userSID string) (*manager.UserLevel, error) {
	var level manager.UserLevel
	fs.Func("level", "level of the user manager", func(value string) (err error) {
		level.Level, err = protocol.ParseLevel(value)
		return err
	})
	fs.StringVar(&level.InstanceID, "instance", "", "ID of this start of the user manager")
	fs.Func("logon", "logon of the user manager", func(value string) error {
		if value != protocol.LevelLogonS4U && value != protocol.LevelLogonSession {
			return fmt.Errorf("use %s or %s", protocol.LevelLogonS4U, protocol.LevelLogonSession)
		}
		level.Logon = value
		return nil
	})
	fs.Func("logon-session", "session of that logon", func(value string) error {
		session, err := strconv.ParseUint(value, 10, 32)
		if err != nil {
			return err
		}
		id := uint32(session)
		level.LogonSession = &id
		return nil
	})
	return func(userSID string) (*manager.UserLevel, error) {
		switch {
		case level == manager.UserLevel{}:
			return nil, nil
		case level.Level == "":
			return nil, errors.New("--instance, --logon and --logon-session need --level")
		case userSID == "":
			return nil, errors.New("--level needs --user-manager")
		}
		return &level, nil
	}
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "floor" {
		return runFloor(args[1:], stdout, stderr, floorEnv{build: runningBuild(), stopped: systemStopped})
	}
	if code, ok := runStoreCopy(args, stderr); ok {
		return code
	}
	for _, a := range args {
		switch a {
		case "-h", "-help", "--help":
			fmt.Fprint(stdout, usage)
			return 0
		case "-version", "--version":
			fmt.Fprintf(stdout, "winunitd %s\n", version.Version)
			return 0
		}
	}

	cmd := ""
	flagArgs := args
	if len(args) > 0 {
		switch args[0] {
		case "install", "uninstall":
			cmd = args[0]
			flagArgs = args[1:]
		}
	}

	fs := flag.NewFlagSet("winunitd", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	baseDir := fs.String("base-dir", manager.DefaultBaseDir(), "data directory")
	userSID := fs.String("user-manager", "", "run as per-user manager for SID")
	level := levelFlags(fs)
	if err := fs.Parse(flagArgs); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "winunitd: unexpected argument %q\n", fs.Arg(0))
		fmt.Fprint(stderr, usage)
		return 2
	}

	baseSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "base-dir" {
			baseSet = true
		}
	})

	userLevel, err := level(*userSID)
	if err != nil {
		fmt.Fprintf(stderr, "winunitd: %v\n", err)
		return 2
	}

	switch cmd {
	case "install":
		exe, err := os.Executable()
		if err != nil {
			fmt.Fprintf(stderr, "winunitd: %v\n", err)
			return 1
		}
		if err := runtime.Install(exe, *baseDir); err != nil {
			fmt.Fprintf(stderr, "winunitd: install: %v\n", err)
			return 1
		}
		fmt.Fprintf(stderr, "winunitd: installed service %s (%s)\n", runtime.ServiceName, runtime.DisplayName)
		return 0
	case "uninstall":
		if err := runtime.Uninstall(); err != nil {
			fmt.Fprintf(stderr, "winunitd: uninstall: %v\n", err)
			return 1
		}
		fmt.Fprintf(stderr, "winunitd: removed service %s\n", runtime.ServiceName)
		return 0
	}

	if *userSID != "" {
		if !protocol.ValidSID(*userSID) {
			fmt.Fprintf(stderr, "winunitd: invalid SID %q\n", *userSID)
			return 2
		}
		dir := *baseDir
		if !baseSet {
			dir = ""
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		if err := serveUser(ctx, *userSID, dir, userLevel, stderr); err != nil && !runtime.IsCancellation(err) {
			fmt.Fprintf(stderr, "winunitd: %v\n", err)
			return 1
		}
		return 0
	}

	asService, err := runtime.RunningAsService()
	if err != nil {
		fmt.Fprintf(stderr, "winunitd: %v\n", err)
		return 1
	}
	if asService {
		sessionCh := make(chan struct{}, 1)
		clockCh := make(chan struct{}, 1)
		err := runtime.RunHostReady(func(ctx context.Context, ready func()) error {
			return serveReady(ctx, *baseDir, stderr, sessionCh, clockCh, ready)
		}, func() {
			select {
			case sessionCh <- struct{}{}:
			default:
			}
		}, func() {
			select {
			case clockCh <- struct{}{}:
			default:
			}
		})
		if err != nil {
			fmt.Fprintf(stderr, "winunitd: %v\n", err)
			return 1
		}
		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := serve(ctx, *baseDir, stderr, nil, nil); err != nil && !runtime.IsCancellation(err) {
		fmt.Fprintf(stderr, "winunitd: %v\n", err)
		return 1
	}
	return 0
}
