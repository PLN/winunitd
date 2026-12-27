//go:build windows

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
	"golang.org/x/sys/windows"
)

// levelManagerCommand is a user manager for a level on isolated pipes: pipe
// stands for the old name, levelTestPipe(pipe, level) for that of the level.
// administrators is what the manager is to find in its token, "1" or "0", or
// empty to let it look.
func levelManagerCommand(ctx context.Context, t *testing.T, pipe, sid, programData, administrators string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"--user-manager", sid}, args...)...)
	cmd.Env = append(os.Environ(), "WINUNITD_TEST_DAEMON=1", "WINUNITD_TEST_USER_PIPE="+pipe,
		"WINUNITD_TEST_ADMINISTRATORS="+administrators, "ProgramData="+programData)
	return cmd
}

func TestLevelManagerServesItsPipeAndTheOldName(t *testing.T) {
	sid, err := protocol.CurrentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		level protocol.Level
		taken bool // by another process
	}{
		{"background", protocol.LevelBackground, false},
		{"background without the old name", protocol.LevelBackground, true},
		{"session of an account without background", protocol.LevelSession, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pipe := newTestUserPipe()
			if tc.taken {
				lis, err := protocol.ListenUserPipe(pipe, sid, false)
				if err != nil {
					t.Fatal(err)
				}
				defer lis.Close()
			}
			programData := t.TempDir()
			writeAccountLevels(t, filepath.Join(programData, "winunitd"), sid,
				`{"sid":"`+sid+`","levels":{"background":{"state":"not-allowed"},"session":{"state":"running"},"session-admin":{"state":"not-allowed"}}}`)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cmd := levelManagerCommand(ctx, t, pipe, sid, programData, "0", "--base-dir", t.TempDir(),
				"--level", string(tc.level), "--instance", "start-1", "--logon", "session", "--logon-session", "3")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()

			pipes := []string{levelTestPipe(pipe, tc.level), pipe}
			if tc.taken {
				pipes = pipes[:1]
			}
			for _, name := range pipes {
				client := dialLevelManager(ctx, t, name)
				status, err := client.Status(ctx, "")
				if err != nil {
					t.Fatal(err)
				}
				m := status.Machine
				if m.Level != tc.level || m.InstanceID != "start-1" || m.ManagerLogon != "session" ||
					m.ManagerLogonSession == nil || *m.ManagerLogonSession != 3 || m.FullRights == nil || *m.FullRights {
					t.Errorf("status = %+v", m)
				}
				unit, err := client.Status(ctx, "default.target")
				if err != nil || unit.Unit.Level != tc.level || unit.Unit.InstanceID != "start-1" {
					t.Errorf("unit status = %+v, %v", unit, err)
				}
				capabilities, err := client.Capabilities(ctx)
				if err != nil || capabilities.Level != tc.level || !slices.Contains(capabilities.Features, protocol.FeatureUserLevels) {
					t.Errorf("capabilities = %+v, %v", capabilities, err)
				}
			}
		})
	}
}

// The whole manager with full rights: it accepts a protected directory, writes
// its logs there and answers a caller with full rights on both names.
func TestProtectedManagerServesFullRightsCallers(t *testing.T) {
	if enabled, err := runtime.AdministratorsEnabled(); err != nil || !enabled {
		t.Skipf("needs a process with Administrators enabled (enabled=%t, %v)", enabled, err)
	}
	sid, err := protocol.CurrentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	sd, err := windows.SecurityDescriptorFromString("O:BAD:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)S:(ML;OICI;NW;;;HI)")
	if err != nil {
		t.Fatal(err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	label, _, err := sd.SACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(base, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|
		windows.PROTECTED_DACL_SECURITY_INFORMATION|windows.LABEL_SECURITY_INFORMATION, owner, nil, dacl, label); err != nil {
		t.Fatal(err)
	}
	pipe := newTestUserPipe()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := levelManagerCommand(ctx, t, pipe, sid, t.TempDir(), "", "--base-dir", base, "--level", "background")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	for _, name := range []string{levelTestPipe(pipe, protocol.LevelBackground), pipe} {
		status, err := dialLevelManager(ctx, t, name).Status(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		m := status.Machine
		if m.FullRights == nil || !*m.FullRights || m.DaemonLogErrors != 0 || m.UnitDirectory != filepath.Join(base, "units") {
			t.Errorf("status = %+v", m)
		}
	}
}

func dialLevelManager(ctx context.Context, t *testing.T, pipe string) *protocol.Client {
	t.Helper()
	for {
		conn, err := protocol.DialPipe(ctx, pipe)
		if err == nil {
			t.Cleanup(func() { _ = conn.Close() })
			return protocol.NewClient(conn)
		}
		if ctx.Err() != nil {
			t.Fatalf("%s does not answer: %v", pipe, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A manager that may not start leaves the data directory as it found it: with
// full rights it must not write where others can change what it writes.
func TestLevelManagerRefusesWithoutWriting(t *testing.T) {
	sid, err := protocol.CurrentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, level, administrators, base, want string }{
		{"background in an unprotected directory", "background", "1", "", "unsafe data directory for level background"},
		{"session-admin in an unprotected directory", "session-admin", "1", "", "unsafe data directory for level session-admin"},
		{"session-admin without full rights", "session-admin", "0", "", "Administrators enabled"},
		{"background in a relative directory", "background", "1", "store", "absolute --base-dir"},
		{"background of a standard user in a relative directory", "background", "0", "store", "absolute --base-dir"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, flag := t.TempDir(), tc.base
			if flag == "" {
				flag = base
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			out, err := levelManagerCommand(ctx, t, newTestUserPipe(), sid, t.TempDir(), tc.administrators,
				"--base-dir", flag, "--level", tc.level).CombinedOutput()
			if err == nil || ctx.Err() != nil || !strings.Contains(string(out), tc.want) {
				t.Errorf("manager did not refuse: %v: %s", err, out)
			}
			if entries, err := os.ReadDir(base); err != nil || len(entries) != 0 {
				t.Errorf("manager wrote to the directory: %v, %v", entries, err)
			}
		})
	}
}

// The service replaces the state file right after it launched a session manager,
// which reads it at that moment.
func TestOldNameIsDecidedWhileTheStateFileIsBusy(t *testing.T) {
	const sid = "S-1-5-21-1-2-3-1001"
	root := t.TempDir()
	writeAccountLevels(t, root, sid,
		`{"sid":"`+sid+`","levels":{"background":{"state":"not-allowed"},"session":{"state":"starting"},"session-admin":{"state":"not-allowed"}}}`)
	path, err := windows.UTF16PtrFromString(filepath.Join(root, "levels", sid+".json"))
	if err != nil {
		t.Fatal(err)
	}
	for range 5 { // a slow machine can use up the reader's patience
		h, err := windows.CreateFile(path, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		released := make(chan struct{})
		time.AfterFunc(30*time.Millisecond, func() { _ = windows.CloseHandle(h); close(released) })
		allowed := backgroundNotAllowed(root, sid)
		<-released
		if allowed {
			return
		}
	}
	t.Fatal("a file in use for a moment was taken to say nothing")
}
