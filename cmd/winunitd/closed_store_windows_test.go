//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/journal"
	"github.com/PLN/winunitd/internal/protocol"
	"golang.org/x/sys/windows"
)

// closedStore is a store as a standard user's background manager gets it: full
// control for the account sid, and nothing for it on the two directories above.
func closedStore(t *testing.T, sid string) string {
	t.Helper()
	users := filepath.Join(t.TempDir(), "users")
	account := filepath.Join(users, sid)
	store := filepath.Join(account, "background")
	if err := os.MkdirAll(store, 0o755); err != nil {
		t.Fatal(err)
	}
	protect := func(path, sddl string) {
		t.Helper()
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatal(err)
		}
		dacl, _, err := sd.DACL()
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
			t.Fatalf("protect %s: %v", path, err)
		}
	}
	open := "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;" + sid + ")"
	protect(store, open)
	// Not even Administrators, whom this test may run as.
	t.Cleanup(func() { protect(users, open); protect(account, open) })
	protect(account, "D:P(A;;FA;;;SY)")
	protect(users, "D:P(A;;FA;;;SY)")
	for _, dir := range []string{users, account} {
		if _, err := os.ReadDir(dir); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("%s is not closed: %v", dir, err)
		}
	}
	return store
}

// A manager does all its work in a store whose parents it cannot read: its
// logs, enablement, a boot, timers and the units' own processes.
func TestManagerRunsInAStoreWithClosedParents(t *testing.T) {
	sid, err := protocol.CurrentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	base := closedStore(t, sid)
	exe, err := json.Marshal([]string{os.Args[0]})
	if err != nil {
		t.Fatal(err)
	}
	command, err := json.Marshal([]string{filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), "/d", "/c", `.\say.cmd`})
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(base, "out.txt")
	if err := os.MkdirAll(filepath.Join(base, "units"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"work.service": fmt.Sprintf("[Service]\nType=oneshot\nExecStart=%s\nWorkingDirectory=%s\nEnvironment=\"WINUNITD_USER_ONESHOT=%s\"\n[Install]\nWantedBy=default.target\n", exe, base, out),
		"say.service":  fmt.Sprintf("[Service]\nType=oneshot\nExecStart=%s\nWorkingDirectory=%s\n", command, filepath.Join(base, "units")),
		"say.timer":    "[Timer]\nOnStartupSec=1ms\nOnCalendar=daily\nPersistent=yes\n[Install]\nWantedBy=timers.target\n",
		"say.cmd":      "@echo off\r\necho said in %CD%\r\n",
	} {
		if err := os.WriteFile(filepath.Join(base, "units", name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	programData := t.TempDir()
	run := func(use func(*protocol.Client)) {
		t.Helper()
		pipe := newTestUserPipe()
		cmd := levelManagerCommand(ctx, t, pipe, sid, programData, "0", "--base-dir", base, "--level", "background")
		var stderr strings.Builder
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		ended := make(chan struct{})
		go func() { _ = cmd.Wait(); close(ended) }()
		defer func() {
			_ = cmd.Process.Kill()
			<-ended
			if t.Failed() {
				t.Logf("manager: %s", stderr.String())
			}
		}()
		for {
			conn, err := protocol.DialPipe(ctx, levelTestPipe(pipe, protocol.LevelBackground))
			if err == nil {
				defer conn.Close()
				use(protocol.NewClient(conn))
				return
			}
			select {
			case <-ended:
				t.Fatalf("the manager ended: %v", cmd.ProcessState)
			case <-ctx.Done():
				t.Fatal(err)
			case <-time.After(20 * time.Millisecond):
			}
		}
	}

	run(func(client *protocol.Client) {
		for _, unit := range []string{"work.service", "say.timer"} {
			if _, err := client.Enable(ctx, unit); err != nil {
				t.Fatalf("enable %s: %v", unit, err)
			}
		}
		if _, err := client.DaemonReload(ctx); err != nil {
			t.Fatal(err)
		}
	})
	run(func(client *protocol.Client) { // the boot starts both
		waitForFile(t, out)
		for {
			logs, err := client.Logs(ctx, protocol.LogsParams{Unit: "say.service"})
			if err != nil {
				t.Fatal(err)
			}
			said := false
			for _, entry := range logs.Entries {
				said = said || strings.Contains(entry.Message, "said in "+filepath.Join(base, "units"))
			}
			if said {
				break
			}
			if ctx.Err() != nil {
				t.Fatalf("logs %+v", logs.Entries)
			}
			time.Sleep(20 * time.Millisecond)
		}
		status, err := client.Status(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		m := status.Machine
		complaint := slices.ContainsFunc(m.DaemonEvents, func(e protocol.DaemonEvent) bool { return e.Code != journal.DaemonEventOpen })
		if m.State != "running" || m.DaemonLogErrors != 0 || complaint {
			t.Errorf("status %+v", m)
		}
		timer, err := client.Status(ctx, "say.timer")
		if err != nil || timer.Unit.TimerStorageState == "failed" {
			t.Errorf("timer %+v, %v", timer, err)
		}
	})
	for _, name := range []string{"daemon/daemon.log", "daemon/crash.txt", "runtime/timers"} {
		if _, err := os.Stat(filepath.Join(base, name)); err != nil {
			t.Error(err)
		}
	}
}
