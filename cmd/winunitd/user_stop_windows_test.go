//go:build windows

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/journal"
	"github.com/PLN/winunitd/internal/manager"
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
)

// askedUserProc is a real user manager process that is asked through a file.
type askedUserProc struct {
	*execUserProc
	stopFile string
}

func (p *askedUserProc) RequestStop() error { return os.WriteFile(p.stopFile, nil, 0o600) }

// The system manager asks a user manager to stop: it runs ExecStop=, closes its
// log and exits by itself. One that was asked before it was ready starts none
// of its units.
func TestUserManagerStopsInOrderWhenAsked(t *testing.T) {
	sid, err := protocol.CurrentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	info, err := runtime.CurrentUserInfo()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"running", "starting"} {
		early := name == "starting"
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			if err := os.MkdirAll(filepath.Join(base, "units"), 0o755); err != nil {
				t.Fatal(err)
			}
			started := filepath.Join(base, "started")
			stopped := started + ".end"
			start, err := json.Marshal([]string{os.Args[0]})
			if err != nil {
				t.Fatal(err)
			}
			stop, err := json.Marshal([]string{filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), "/d", "/c", "mkdir", stopped})
			if err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf("[Service]\nExecStart=%s\nExecStop=%s\nEnvironment=\"WINUNITD_USER_PENDING_NOTIFY=%s\"\n[Install]\nWantedBy=default.target\n", start, stop, started)
			if err := os.WriteFile(filepath.Join(base, "units", "work.service"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			m, err := manager.New(manager.Config{BaseDir: base, UserScope: true})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.Reload(); err != nil {
				t.Fatal(err)
			}
			if _, err := m.Enable("work.service"); err != nil {
				t.Fatal(err)
			}
			m.Close()
			if err := os.Remove(journal.DaemonLogPath(base)); err != nil {
				t.Fatal(err)
			}
			stopFile := filepath.Join(base, "stop")
			if early {
				if err := os.WriteFile(stopFile, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var out strings.Builder
			var proc *askedUserProc
			var reports []string
			h := manager.NewUserHost(manager.UserHostConfig{
				Admission:      manager.UserAdmission{Mode: "unit-files"},
				ProbeUserUnits: func(*runtime.UserToken) (bool, error) { return true, nil },
				QueryToken:     func(uint32) (*runtime.UserToken, error) { return &runtime.UserToken{Info: info}, nil },
				Sessions:       func() ([]uint32, error) { return nil, nil },
				ReportStop:     func(reason string) { reports = append(reports, reason) },
				Start: func(spec runtime.UserManagerSpec) (runtime.UserManagerProc, error) {
					cmd := exec.Command(os.Args[0], runtime.UserManagerArgs(spec.SID, []string{"--base-dir", base})...)
					cmd.Env = append(os.Environ(), "WINUNITD_TEST_DAEMON=1", "WINUNITD_TEST_USER_PIPE="+newTestUserPipe(), "WINUNITD_TEST_STOP_FILE="+stopFile)
					cmd.Stdout, cmd.Stderr = &out, &out
					if err := cmd.Start(); err != nil {
						return nil, err
					}
					proc = &askedUserProc{execUserProc: &execUserProc{cmd: cmd, sid: spec.SID, done: make(chan struct{})}, stopFile: stopFile}
					go func() { _ = cmd.Wait(); close(proc.done) }()
					return proc, nil
				},
			})
			t.Cleanup(h.Close)
			h.Logon(1)
			if proc == nil {
				t.Fatal("no user manager")
			}
			if early {
				select {
				case <-proc.done:
				case <-time.After(20 * time.Second):
					t.Fatal("the manager did not stop")
				}
			} else {
				waitForFile(t, started)
			}
			h.Logoff(1)
			if h.Alive(sid) || !proc.cmd.ProcessState.Success() || len(reports) != 0 {
				t.Fatalf("exit %v, reports %q\n%s", proc.cmd.ProcessState, reports, out.String())
			}
			_, startErr := os.Stat(started)
			_, stopErr := os.Stat(stopped)
			if ran := startErr == nil; ran == early || (stopErr == nil) != ran {
				t.Fatalf("unit started: %v, ExecStop ran: %v\n%s", startErr, stopErr, out.String())
			}
			if log := readFile(t, journal.DaemonLogPath(base)); !strings.Contains(log, journal.DaemonEventClose) || strings.Contains(log, journal.DaemonEventStopFailed) {
				t.Fatalf("daemon log:\n%s", log)
			}
		})
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
	}
	t.Fatalf("%s did not appear", path)
}
