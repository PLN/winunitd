package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/manager"
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/runtime/runtimetest"
	"github.com/PLN/winunitd/internal/version"
)

func TestRunHelp(t *testing.T) {
	var out, errb bytes.Buffer
	code := run([]string{"--help"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out.String(), "verify") {
		t.Fatalf("help missing verify: %s", out.String())
	}
	if !strings.Contains(out.String(), "list-units") {
		t.Fatalf("help missing list-units: %s", out.String())
	}
	if !strings.Contains(out.String(), "--user") {
		t.Fatalf("help missing --user: %s", out.String())
	}
	if !strings.Contains(out.String(), "before or after the verb") {
		t.Fatalf("help missing --user placement: %s", out.String())
	}
	if !strings.Contains(out.String(), "exit 0 active") {
		t.Fatalf("help missing status exit codes: %s", out.String())
	}
	if !strings.Contains(out.String(), "enable-linger") {
		t.Fatalf("help missing enable-linger: %s", out.String())
	}
	if !strings.Contains(out.String(), `\\.\pipe\winunitd\user\`) {
		t.Fatalf("help missing user pipe: %s", out.String())
	}
	if !strings.Contains(out.String(), "--follow") || !strings.Contains(out.String(), "--since") {
		t.Fatalf("help missing logs flags: %s", out.String())
	}
	if !strings.Contains(out.String(), "--version") {
		t.Fatalf("help missing --version: %s", out.String())
	}
}

func TestRunVersion(t *testing.T) {
	for _, flag := range []string{"--version", "-version"} {
		var out, errb bytes.Buffer
		code := run([]string{flag}, &out, &errb)
		if code != 0 {
			t.Fatalf("%s exit %d stderr=%s", flag, code, errb.String())
		}
		want := "winctl " + version.Version
		if !strings.Contains(out.String(), want) {
			t.Fatalf("%s stdout=%q want %q", flag, out.String(), want)
		}
		if version.Version != "0.6.5" {
			t.Fatalf("version.Version = %q, want 0.6.5", version.Version)
		}
	}
	var out, errb bytes.Buffer
	code := run([]string{"--user", "--version"}, &out, &errb)
	if code != 0 {
		t.Fatalf("--user --version exit %d stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "winctl "+version.Version) {
		t.Fatalf("--user --version stdout=%q", out.String())
	}
}

func TestRunVerify(t *testing.T) {
	dir := t.TempDir()
	ok := filepath.Join(dir, "ok.service")
	if err := os.WriteFile(ok, []byte(`
[Service]
Type=simple
ExecStart=C:\Tools\foo.exe
WorkingDirectory=C:\Tools
`), 0o644); err != nil {
		t.Fatal(err)
	}
	warn := filepath.Join(dir, "warn.service")
	if err := os.WriteFile(warn, []byte(`
[Service]
ExecStart=C:\Tools\foo.exe
`), 0o644); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "bad.service")
	if err := os.WriteFile(bad, []byte(`
[Service]
ExecStart=foo.exe
KillMode=job
`), 0o644); err != nil {
		t.Fatal(err)
	}
	timer := filepath.Join(dir, "foo.timer")
	if err := os.WriteFile(timer, []byte(`
[Timer]
OnCalendar=daily
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "watch.service"), []byte(`
[Service]
Type=oneshot
ExecStart=C:\Tools\run-once.exe
WorkingDirectory=C:\Tools
`), 0o644); err != nil {
		t.Fatal(err)
	}
	regOK := filepath.Join(dir, "watch.registry")
	if err := os.WriteFile(regOK, []byte(`
[Registry]
RegistryChanged=HKLM\Software\Example
`), 0o644); err != nil {
		t.Fatal(err)
	}
	regHKCU := filepath.Join(dir, "userwatch.registry")
	if err := os.WriteFile(filepath.Join(dir, "userwatch.service"), []byte(`
[Service]
Type=oneshot
ExecStart=C:\Tools\run-once.exe
WorkingDirectory=C:\Tools
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(regHKCU, []byte(`
[Registry]
RegistryChanged=HKCU\Software\Example
`), 0o644); err != nil {
		t.Fatal(err)
	}
	regOrphan := filepath.Join(dir, "orphan.registry")
	if err := os.WriteFile(regOrphan, []byte(`
[Registry]
RegistryChanged=HKLM\Software\Example
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "applog.service"), []byte(`
[Service]
Type=oneshot
ExecStart=C:\Tools\run-once.exe
WorkingDirectory=C:\Tools
`), 0o644); err != nil {
		t.Fatal(err)
	}
	evtOK := filepath.Join(dir, "applog.eventlog")
	if err := os.WriteFile(evtOK, []byte(`
[EventLog]
EventLogTrigger=Application:EventID=1234
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "syslog.service"), []byte(`
[Service]
Type=oneshot
ExecStart=C:\Tools\run-once.exe
WorkingDirectory=C:\Tools
`), 0o644); err != nil {
		t.Fatal(err)
	}
	evtSystem := filepath.Join(dir, "syslog.eventlog")
	if err := os.WriteFile(evtSystem, []byte(`
[EventLog]
EventLogTrigger=System:EventID=1
`), 0o644); err != nil {
		t.Fatal(err)
	}
	evtBad := filepath.Join(dir, "bad.eventlog")
	if err := os.WriteFile(evtBad, []byte(`
[EventLog]
EventLogTrigger=System:
`), 0o644); err != nil {
		t.Fatal(err)
	}
	evtABC := filepath.Join(dir, "abc.eventlog")
	if err := os.WriteFile(evtABC, []byte(`
[EventLog]
EventLogTrigger=EventID=abc
`), 0o644); err != nil {
		t.Fatal(err)
	}
	evtOrphan := filepath.Join(dir, "orphan.eventlog")
	if err := os.WriteFile(evtOrphan, []byte(`
[EventLog]
EventLogTrigger=Application:EventID=1
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "incoming.service"), []byte(`
[Service]
Type=oneshot
ExecStart=C:\Tools\run-once.exe
WorkingDirectory=C:\Tools
`), 0o644); err != nil {
		t.Fatal(err)
	}
	pathOK := filepath.Join(dir, "incoming.path")
	if err := os.WriteFile(pathOK, []byte(`
[Path]
PathChanged=C:\Data\incoming
`), 0o644); err != nil {
		t.Fatal(err)
	}
	pathExistsOK := filepath.Join(dir, "ready.path")
	if err := os.WriteFile(pathExistsOK, []byte(`
[Path]
PathExists=C:\Data\ready.flag
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ready.service"), []byte(`
[Service]
Type=oneshot
ExecStart=C:\Tools\run-once.exe
WorkingDirectory=C:\Tools
`), 0o644); err != nil {
		t.Fatal(err)
	}
	pathOrphan := filepath.Join(dir, "orphan.path")
	if err := os.WriteFile(pathOrphan, []byte(`
[Path]
PathChanged=C:\Data\incoming
`), 0o644); err != nil {
		t.Fatal(err)
	}
	pathBad := filepath.Join(dir, "rel.path")
	if err := os.WriteFile(pathBad, []byte(`
[Path]
PathChanged=incoming
`), 0o644); err != nil {
		t.Fatal(err)
	}
	pathExistsBad := filepath.Join(dir, "rel-exists.path")
	if err := os.WriteFile(pathExistsBad, []byte(`
[Path]
PathExists=ready.flag
`), 0o644); err != nil {
		t.Fatal(err)
	}
	scm := filepath.Join(dir, "mssql.service")
	if err := os.WriteFile(scm, []byte(`
[Service]
Type=scm
ServiceName=MSSQLSERVER
`), 0o644); err != nil {
		t.Fatal(err)
	}
	scmBad := filepath.Join(dir, "bad-scm.service")
	if err := os.WriteFile(scmBad, []byte(`
[Service]
Type=scm
`), 0o644); err != nil {
		t.Fatal(err)
	}
	task := filepath.Join(dir, "legacy-backup.service")
	if err := os.WriteFile(task, []byte(`
[Service]
Type=scheduled-task
TaskName=\Backups\LegacyBackup
`), 0o644); err != nil {
		t.Fatal(err)
	}
	taskBad := filepath.Join(dir, "bad-task.service")
	if err := os.WriteFile(taskBad, []byte(`
[Service]
Type=scheduled-task
`), 0o644); err != nil {
		t.Fatal(err)
	}
	taskExec := filepath.Join(dir, "task-exec.service")
	if err := os.WriteFile(taskExec, []byte(`
[Service]
Type=scheduled-task
TaskName=\Backups\LegacyBackup
ExecStart=C:\Tools\foo.exe
`), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("ok", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", ok}, &out, &errb)
		if code != 0 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(out.String(), "ok.service: verified") {
			t.Fatalf("stdout=%s", out.String())
		}
	})

	t.Run("working directory warning still verifies", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", warn}, &out, &errb)
		if code != 0 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "WorkingDirectory is omitted") {
			t.Fatalf("stderr=%s", errb.String())
		}
		if !strings.Contains(out.String(), "warn.service: verified") {
			t.Fatalf("stdout=%s", out.String())
		}
	})

	t.Run("unknown and relative fail", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", bad}, &out, &errb)
		if code != 1 {
			t.Fatalf("exit %d, want 1; stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		s := errb.String()
		if !strings.Contains(s, "absolute path") {
			t.Fatalf("missing relative ExecStart: %s", s)
		}
		if !strings.Contains(s, `unknown directive "KillMode"`) {
			t.Fatalf("unknown directive should fail: %s", s)
		}
		if strings.Contains(out.String(), ": verified") {
			t.Fatalf("failed unit should not be verified: %s", out.String())
		}
	})

	t.Run("timer target", func(t *testing.T) {
		for _, tc := range []struct {
			target, missing string
			user            bool
		}{
			{"foo.service", "missing unit foo.service", false},
			{"ok.service", "", false},
			{"default.target", "", false},
			{"defualt.target", "missing unit defualt.target", false},
			{"graphical-session.target", "missing unit graphical-session.target", false},
			{"graphical-session.target", "", true},
		} {
			path := filepath.Join(dir, "target.timer")
			if err := os.WriteFile(path, []byte("[Timer]\nOnCalendar=daily\nUnit="+tc.target+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			var out, errb bytes.Buffer
			code := runVerify([]string{path}, tc.user, &out, &errb)
			if (code == 0) != (tc.missing == "") || !strings.Contains(errb.String(), tc.missing) {
				t.Errorf("%s, user=%t: exit %d stderr=%s", tc.target, tc.user, code, errb.String())
			}
		}
	})

	t.Run("timer implicit unit", func(t *testing.T) {
		// foo.service is needed beside it
		if err := os.WriteFile(filepath.Join(dir, "foo.service"), []byte("[Service]\nExecStart=C:\\Tools\\foo.exe\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var out, errb bytes.Buffer
		code := run([]string{"verify", timer}, &out, &errb)
		if code != 0 {
			t.Fatalf("exit %d stdout=%s", code, out.String())
		}
		if !strings.Contains(out.String(), "foo.timer: verified") {
			t.Fatalf("stdout=%s", out.String())
		}
	})

	t.Run("registry pair", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", regOK}, &out, &errb)
		if code != 0 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(out.String(), "watch.registry: verified") {
			t.Fatalf("stdout=%s", out.String())
		}
	})

	t.Run("registry missing companion", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", regOrphan}, &out, &errb)
		if code != 1 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "missing companion orphan.service") {
			t.Fatalf("stderr=%s", errb.String())
		}
	})

	t.Run("system HKCU registry fails", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", regHKCU}, &out, &errb)
		if code != 1 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "HKCU") {
			t.Fatalf("stderr=%s", errb.String())
		}
	})

	t.Run("user HKCU registry verifies", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"--user", "verify", regHKCU}, &out, &errb)
		if code != 0 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(out.String(), "userwatch.registry: verified") {
			t.Fatalf("stdout=%s", out.String())
		}
	})

	t.Run("eventlog pair", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", evtOK}, &out, &errb)
		if code != 0 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(out.String(), "applog.eventlog: verified") {
			t.Fatalf("stdout=%s", out.String())
		}
	})

	t.Run("eventlog missing companion", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", evtOrphan}, &out, &errb)
		if code != 1 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "missing companion orphan.service") {
			t.Fatalf("stderr=%s", errb.String())
		}
	})

	t.Run("user System eventlog fails", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"--user", "verify", evtSystem}, &out, &errb)
		if code != 1 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "System") {
			t.Fatalf("stderr=%s", errb.String())
		}
	})

	t.Run("system System eventlog verifies", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", evtSystem}, &out, &errb)
		if code != 0 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(out.String(), "syslog.eventlog: verified") {
			t.Fatalf("stdout=%s", out.String())
		}
	})

	t.Run("eventlog System: fails", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", evtBad}, &out, &errb)
		if code != 1 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "EventID") {
			t.Fatalf("stderr=%s", errb.String())
		}
	})

	t.Run("eventlog EventID=abc fails", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", evtABC}, &out, &errb)
		if code != 1 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "EventID") {
			t.Fatalf("stderr=%s", errb.String())
		}
	})

	t.Run("path pair", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", pathOK}, &out, &errb)
		if code != 0 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(out.String(), "incoming.path: verified") {
			t.Fatalf("stdout=%s", out.String())
		}
	})

	t.Run("path missing companion", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", pathOrphan}, &out, &errb)
		if code != 1 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "missing companion orphan.service") {
			t.Fatalf("stderr=%s", errb.String())
		}
	})

	t.Run("path relative fails", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", pathBad}, &out, &errb)
		if code != 1 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "absolute Windows path") {
			t.Fatalf("stderr=%s", errb.String())
		}
	})

	t.Run("path PathExists pair", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", pathExistsOK}, &out, &errb)
		if code != 0 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(out.String(), "ready.path: verified") {
			t.Fatalf("stdout=%s", out.String())
		}
	})

	t.Run("path PathExists relative fails", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", pathExistsBad}, &out, &errb)
		if code != 1 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "absolute Windows path") {
			t.Fatalf("stderr=%s", errb.String())
		}
	})

	t.Run("missing path", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify"}, &out, &errb)
		if code != 2 {
			t.Fatalf("exit %d", code)
		}
	})

	t.Run("missing file", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", filepath.Join(dir, "absent.service")}, &out, &errb)
		if code != 1 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "absent.service") {
			t.Fatalf("stderr=%s", errb.String())
		}
	})

	t.Run("type scm", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", scm}, &out, &errb)
		if code != 0 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(out.String(), "mssql.service: verified") {
			t.Fatalf("stdout=%s", out.String())
		}
	})

	t.Run("type scm missing ServiceName", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", scmBad}, &out, &errb)
		if code != 1 {
			t.Fatalf("exit %d, want 1; stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "ServiceName is required for Type=scm") {
			t.Fatalf("stderr=%s", errb.String())
		}
	})

	t.Run("type scheduled-task", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", task}, &out, &errb)
		if code != 0 {
			t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(out.String(), "legacy-backup.service: verified") {
			t.Fatalf("stdout=%s", out.String())
		}
	})

	t.Run("type scheduled-task missing TaskName", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", taskBad}, &out, &errb)
		if code != 1 {
			t.Fatalf("exit %d, want 1; stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "TaskName is required for Type=scheduled-task") {
			t.Fatalf("stderr=%s", errb.String())
		}
	})

	t.Run("type scheduled-task rejects ExecStart", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := run([]string{"verify", taskExec}, &out, &errb)
		if code != 1 {
			t.Fatalf("exit %d, want 1; stdout=%s stderr=%s", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "ExecStart is not valid for Type=scheduled-task") {
			t.Fatalf("stderr=%s", errb.String())
		}
	})

	for _, tt := range []struct {
		name    string
		src     string
		wantErr string
	}{
		{"MemoryMax=abc", "MemoryMax=abc\n", `invalid MemoryMax "abc"`},
		{"ProcessLimit=-1", "ProcessLimit=-1\n", `invalid ProcessLimit "-1"`},
		{"PriorityClass=realtime", "PriorityClass=realtime\n", `invalid PriorityClass "realtime"`},
		{"CPUWeight=0", "CPUWeight=0\n", `invalid CPUWeight "0"`},
		{"CPUQuota=25", "CPUQuota=25\n", `invalid CPUQuota "25"`},
		{"CPUQuota=0%", "CPUQuota=0%\n", `invalid CPUQuota "0%"`},
		{"CPUQuota=101%", "CPUQuota=101%\n", `invalid CPUQuota "101%"`},
		{"CPUQuota=10000%", "CPUQuota=10000%\n", `invalid CPUQuota "10000%"`},
		{"CPUWeight+CPUQuota", "CPUWeight=50\nCPUQuota=25%\n", "CPUWeight and CPUQuota cannot both be set"},
		{"IoPriority=critical", "IoPriority=critical\n", `invalid IoPriority "critical"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := filepath.Join(dir, strings.ReplaceAll(tt.name, "=", "-")+".service")
			body := "[Service]\nExecStart=C:\\Tools\\foo.exe\nWorkingDirectory=C:\\Tools\n" + tt.src
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			var out, errb bytes.Buffer
			code := run([]string{"verify", p}, &out, &errb)
			if code != 1 {
				t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
			}
			if !strings.Contains(errb.String(), tt.wantErr) {
				t.Fatalf("stderr=%s, want %q", errb.String(), tt.wantErr)
			}
		})
	}
}

func TestStartWithoutDaemon(t *testing.T) {
	var out, errb bytes.Buffer
	code := run([]string{"start", "foo"}, &out, &errb)
	if code == 0 {
		t.Fatalf("start without daemon should fail; stderr=%s", errb.String())
	}
	if !strings.Contains(errb.String(), "cannot connect to winunitd") {
		t.Fatalf("stderr=%s", errb.String())
	}
}

func TestUnknownCommand(t *testing.T) {
	var out, errb bytes.Buffer
	code := run([]string{"not-a-verb"}, &out, &errb)
	if code != 2 {
		t.Fatalf("exit %d", code)
	}
}

func TestCLIListUnitsOverPipe(t *testing.T) {
	m, dial, stop := startTestDaemon(t)
	defer stop()
	_ = m

	var out, errb bytes.Buffer
	code := runCLI([]string{"list-units"}, &out, &errb, dial)
	if code != 0 {
		t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "foo.service") {
		t.Fatalf("stdout=%s", out.String())
	}
	if !strings.Contains(out.String(), "inactive") {
		t.Fatalf("stdout=%s", out.String())
	}
}

func TestCLIUserFlagDialsUserManager(t *testing.T) {
	_, sysDial, sysStop := startTestDaemonUnit(t, `
[Unit]
Description=SystemFoo
[Service]
ExecStart=C:\Tools\foo.exe
WorkingDirectory=C:\Tools
`, runtimetest.Launcher())
	defer sysStop()

	userDir := t.TempDir()
	units := filepath.Join(userDir, "units")
	if err := os.MkdirAll(units, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(units, "hermes.service"), []byte(`
[Unit]
Description=Hermes
[Service]
Type=oneshot
ExecStart=C:\Tools\hermes.exe
WorkingDirectory=C:\Tools
[Install]
WantedBy=default.target
`), 0o644); err != nil {
		t.Fatal(err)
	}
	um, err := manager.New(manager.Config{
		BaseDir:               userDir,
		Launch:                runtimetest.Launcher(),
		UserScope:             true,
		HasInteractiveSession: func() bool { return false },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := um.Reload(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { errc <- protocol.Serve(ctx, lis, um, protocol.AllowOwner) }()
	userDial := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, lis.Addr().Network(), lis.Addr().String())
	}
	defer func() {
		um.Close()
		cancel()
		_ = lis.Close()
		select {
		case <-errc:
		case <-time.After(2 * time.Second):
		}
	}()

	var out, errb bytes.Buffer
	code := runCLIUser([]string{"--user", "list-units"}, &out, &errb, sysDial, userDial)
	if code != 0 {
		t.Fatalf("user list exit %d stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "hermes.service") {
		t.Fatalf("user list missing hermes: %s", out.String())
	}
	if !strings.Contains(out.String(), "graphical-session.target") {
		t.Fatalf("user list missing graphical-session.target: %s", out.String())
	}
	if strings.Contains(out.String(), "foo.service") {
		t.Fatalf("user list must not show system units: %s", out.String())
	}

	out.Reset()
	errb.Reset()
	code = runCLIUser([]string{"--user", "status", "graphical-session.target"}, &out, &errb, sysDial, userDial)
	if code != 3 {
		t.Fatalf("user status exit %d want 3 (inactive); stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "graphical-session.target") {
		t.Fatalf("user status missing target: %s", out.String())
	}
	if !strings.Contains(out.String(), "inactive") {
		t.Fatalf("linger-without-session status = %s", out.String())
	}

	out.Reset()
	errb.Reset()
	code = runCLIUser([]string{"status", "--user", "graphical-session.target"}, &out, &errb, sysDial, userDial)
	if code != 3 {
		t.Fatalf("status --user exit %d want 3; stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "graphical-session.target") {
		t.Fatalf("status --user missing target: %s", out.String())
	}

	out.Reset()
	errb.Reset()
	code = runCLIUser([]string{"list-units", "--user"}, &out, &errb, sysDial, userDial)
	if code != 0 {
		t.Fatalf("list-units --user exit %d stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "hermes.service") {
		t.Fatalf("list-units --user missing hermes: %s", out.String())
	}
	if strings.Contains(out.String(), "foo.service") {
		t.Fatalf("list-units --user must not show system units: %s", out.String())
	}

	out.Reset()
	errb.Reset()
	code = runCLIUser([]string{"list-units"}, &out, &errb, sysDial, userDial)
	if code != 0 {
		t.Fatalf("system list exit %d stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "foo.service") {
		t.Fatalf("bare winctl should hit the system pipe: %s", out.String())
	}
	if strings.Contains(out.String(), "hermes.service") {
		t.Fatalf("system list-units must not show user units: %s", out.String())
	}

	out.Reset()
	errb.Reset()
	code = runCLIUser([]string{"--user", "enable", "hermes"}, &out, &errb, sysDial, userDial)
	if code != 0 {
		t.Fatalf("enable exit %d stderr=%s", code, errb.String())
	}
	out.Reset()
	errb.Reset()
	code = runCLIUser([]string{"start", "hermes", "--user"}, &out, &errb, sysDial, userDial)
	if code != 0 {
		t.Fatalf("start --user exit %d stderr=%s", code, errb.String())
	}
}

func TestCLILogsOverPipe(t *testing.T) {
	_, dial, stop := startTestDaemonUnit(t, `
[Unit]
Description=Foo
[Service]
ExecStart=C:\Tools\foo.exe
WorkingDirectory=C:\Tools
`, runtimetest.LauncherOutput("hello from unit\n", "warn from unit\n"))
	defer stop()

	var out, errb bytes.Buffer
	code := runCLI([]string{"start", "foo"}, &out, &errb, dial)
	if code != 0 {
		t.Fatalf("start exit %d stderr=%s", code, errb.String())
	}

	deadline := time.Now().Add(2 * time.Second)
	var logs string
	for time.Now().Before(deadline) {
		out.Reset()
		errb.Reset()
		code = runCLI([]string{"logs", "foo"}, &out, &errb, dial)
		if code != 0 {
			t.Fatalf("logs exit %d stderr=%s", code, errb.String())
		}
		logs = out.String()
		if strings.Contains(logs, "hello from unit") && strings.Contains(logs, "warn from unit") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(logs, "hello from unit") {
		t.Fatalf("logs missing stdout: %s", logs)
	}
	if !strings.Contains(logs, "warn from unit") {
		t.Fatalf("logs missing stderr: %s", logs)
	}

	out.Reset()
	errb.Reset()
	code = runCLI([]string{"list-units"}, &out, &errb, dial)
	if code != 0 {
		t.Fatalf("list exit %d stderr=%s", code, errb.String())
	}
	list := out.String()
	if !strings.Contains(list, "foo.service") || !strings.Contains(list, "active") {
		t.Fatalf("list=%s", list)
	}
	if !strings.Contains(list, "1") {
		t.Fatalf("list missing pid: %s", list)
	}

	out.Reset()
	errb.Reset()
	code = runCLI([]string{"logs", "foo", "--since", "1 hour ago"}, &out, &errb, dial)
	if code != 0 {
		t.Fatalf("logs --since exit %d stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "hello from unit") {
		t.Fatalf("logs --since dropped live lines: %s", out.String())
	}

	out.Reset()
	errb.Reset()
	code = runCLI([]string{"logs", "foo", "--since", "1d"}, &out, &errb, dial)
	if code != 0 {
		t.Fatalf("logs --since 1d exit %d stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "hello from unit") {
		t.Fatalf("logs --since 1d dropped live lines: %s", out.String())
	}

	out.Reset()
	errb.Reset()
	future := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	code = runCLI([]string{"logs", "foo", "--since", future}, &out, &errb, dial)
	if code != 0 {
		t.Fatalf("logs --since future exit %d stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "No journal entries") {
		t.Fatalf("logs --since future = %s", out.String())
	}

	out.Reset()
	errb.Reset()
	code = runCLI([]string{"logs", "foo", "--since", "not-a-time"}, &out, &errb, dial)
	if code == 0 {
		t.Fatal("invalid --since must fail")
	}
	if !strings.Contains(errb.String(), "invalid-params") && !strings.Contains(errb.String(), "cannot parse since") {
		t.Fatalf("invalid --since stderr=%s", errb.String())
	}

	out.Reset()
	errb.Reset()
	code = runCLI([]string{"logs", "foo", "--boot"}, &out, &errb, dial)
	if code != 2 {
		t.Fatalf("unknown flag exit %d", code)
	}

	stopFollow := make(chan struct{})
	close(stopFollow)
	out.Reset()
	errb.Reset()
	c := &cli{stdout: &out, stderr: &errb, dial: dial, followStop: stopFollow}
	code = c.run([]string{"logs", "foo", "--follow"})
	if code != 0 {
		t.Fatalf("logs --follow exit %d stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "hello from unit") {
		t.Fatalf("logs --follow = %s", out.String())
	}
}

func TestParseLogsArgs(t *testing.T) {
	t.Parallel()
	got, errMsg := parseLogsArgs([]string{"foo", "--follow", "--since", "1 hour ago"})
	if errMsg != "" || got.unit != "foo.service" || !got.follow || got.since != "1 hour ago" {
		t.Fatalf("got %+v err %q", got, errMsg)
	}
	got, errMsg = parseLogsArgs([]string{"--follow", "FOO", "--since=1h"})
	if errMsg != "" || got.unit != "foo.service" || !got.follow || got.since != "1h" {
		t.Fatalf("flag order %+v err %q", got, errMsg)
	}
	_, errMsg = parseLogsArgs([]string{"--follow"})
	if errMsg != "unit name required" {
		t.Fatalf("missing unit: %q", errMsg)
	}
	_, errMsg = parseLogsArgs([]string{"foo", "--since"})
	if errMsg == "" {
		t.Fatal("missing --since value")
	}
}

func TestCLIStartAndStatusOverPipe(t *testing.T) {
	// Start is real CreateProcess. Use ping.exe so this is valid on
	// windows-latest; Linux DefaultLauncher is a stub and ignores the path.
	_, dial, stop := startTestDaemonUnit(t, `
[Unit]
Description=Foo
[Service]
Type=simple
ExecStart=C:\Windows\System32\ping.exe
ExecStartArg=-t
ExecStartArg=127.0.0.1
WorkingDirectory=C:\Windows\System32
`, nil)
	defer stop()

	var out, errb bytes.Buffer
	code := runCLI([]string{"start", "foo"}, &out, &errb, dial)
	if code != 0 {
		t.Fatalf("start exit %d stderr=%s", code, errb.String())
	}

	out.Reset()
	errb.Reset()
	code = runCLI([]string{"status", "foo"}, &out, &errb, dial)
	if code != 0 {
		t.Fatalf("status exit %d stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "foo.service") || !strings.Contains(out.String(), "active") {
		t.Fatalf("stdout=%s", out.String())
	}
	if !strings.Contains(out.String(), "Main PID:") {
		t.Fatalf("status missing Main PID: %s", out.String())
	}
	id1 := invocationIDFromStatus(t, out.String())

	if code := runCLI([]string{"stop", "foo"}, &out, &errb, dial); code != 0 {
		t.Fatalf("stop exit %d stderr=%s", code, errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := runCLI([]string{"start", "foo"}, &out, &errb, dial); code != 0 {
		t.Fatalf("second start exit %d stderr=%s", code, errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := runCLI([]string{"status", "foo"}, &out, &errb, dial); code != 0 {
		t.Fatalf("second status exit %d stderr=%s", code, errb.String())
	}
	id2 := invocationIDFromStatus(t, out.String())
	if id2 == id1 {
		t.Fatalf("second start reused InvocationID %s", id1)
	}
}

func invocationIDFromStatus(t *testing.T, status string) string {
	t.Helper()
	for _, line := range strings.Split(status, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "InvocationID=") {
			id := strings.TrimPrefix(line, "InvocationID=")
			if id == "" {
				t.Fatalf("empty InvocationID in: %s", status)
			}
			return id
		}
	}
	t.Fatalf("status missing InvocationID=: %s", status)
	return ""
}

func TestRunStatusHelp(t *testing.T) {
	var out, errb bytes.Buffer
	code := run([]string{"status", "--help"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	s := out.String()
	if !strings.Contains(s, "Exit codes") {
		t.Fatalf("status --help missing exit codes: %s", s)
	}
	if !strings.Contains(s, "3  unit is inactive or failed") {
		t.Fatalf("status --help missing exit 3: %s", s)
	}
	if !strings.Contains(s, "4  unit is not loaded") {
		t.Fatalf("status --help missing exit 4: %s", s)
	}
}

func TestStatusExitCode(t *testing.T) {
	t.Parallel()
	if got := statusExitCode(nil); got != 0 {
		t.Fatalf("nil = %d", got)
	}
	if got := statusExitCode(&protocol.StatusResult{Machine: &protocol.MachineStatus{State: "running"}}); got != 0 {
		t.Fatalf("machine = %d", got)
	}
	if got := statusExitCode(&protocol.StatusResult{Unit: &protocol.UnitStatus{ActiveState: "active"}}); got != 0 {
		t.Fatalf("active = %d", got)
	}
	for _, st := range []string{"inactive", "failed", "activating", "deactivating"} {
		if got := statusExitCode(&protocol.StatusResult{Unit: &protocol.UnitStatus{ActiveState: st}}); got != 3 {
			t.Fatalf("%s = %d, want 3", st, got)
		}
	}
}

func TestCLIStatusExitCodes(t *testing.T) {
	_, dial, stop := startTestDaemon(t)
	defer stop()

	var out, errb bytes.Buffer
	code := runCLI([]string{"status"}, &out, &errb, dial)
	if code != 0 {
		t.Fatalf("machine status exit %d stderr=%s", code, errb.String())
	}

	out.Reset()
	errb.Reset()
	code = runCLI([]string{"status", "foo"}, &out, &errb, dial)
	if code != 3 {
		t.Fatalf("inactive status exit %d want 3; stderr=%s stdout=%s", code, errb.String(), out.String())
	}
	if !strings.Contains(out.String(), "inactive") {
		t.Fatalf("inactive status stdout=%s", out.String())
	}

	out.Reset()
	errb.Reset()
	if code := runCLI([]string{"start", "foo"}, &out, &errb, dial); code != 0 {
		t.Fatalf("start exit %d stderr=%s", code, errb.String())
	}
	out.Reset()
	errb.Reset()
	code = runCLI([]string{"status", "foo"}, &out, &errb, dial)
	if code != 0 {
		t.Fatalf("active status exit %d want 0; stderr=%s stdout=%s", code, errb.String(), out.String())
	}

	out.Reset()
	errb.Reset()
	if code := runCLI([]string{"stop", "foo"}, &out, &errb, dial); code != 0 {
		t.Fatalf("stop exit %d stderr=%s", code, errb.String())
	}
	out.Reset()
	errb.Reset()
	code = runCLI([]string{"status", "foo"}, &out, &errb, dial)
	if code != 3 {
		t.Fatalf("stopped status exit %d want 3; stderr=%s", code, errb.String())
	}

	out.Reset()
	errb.Reset()
	code = runCLI([]string{"status", "missing.service"}, &out, &errb, dial)
	if code != 4 {
		t.Fatalf("not-found status exit %d want 4; stderr=%s", code, errb.String())
	}
	if !strings.Contains(errb.String(), "not-found") && !strings.Contains(errb.String(), "not loaded") {
		t.Fatalf("not-found stderr=%s", errb.String())
	}

	out.Reset()
	errb.Reset()
	code = run([]string{"status", "foo"}, &out, &errb)
	if code == 0 || code == 3 || code == 4 {
		t.Fatalf("transport error exit %d must not be 0/3/4; stderr=%s", code, errb.String())
	}
}

func TestCLIVerifyPathVsUnit(t *testing.T) {
	_, dial, stop := startTestDaemon(t)
	defer stop()

	cwd := t.TempDir()
	t.Chdir(cwd)
	// A cwd file named foo.service must not flip unit-name mode to path mode.
	if err := os.WriteFile("foo.service", []byte("[Service]\nExecStart=foo.exe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	okPath := filepath.Join(cwd, "ok.service")
	if err := os.WriteFile(okPath, []byte(`
[Service]
Type=simple
ExecStart=C:\Tools\foo.exe
WorkingDirectory=C:\Tools
`), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	code := runCLI([]string{"verify", "foo.service"}, &out, &errb, dial)
	if code != 0 {
		t.Fatalf("unit name with cwd file exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "foo.service: verified") {
		t.Fatalf("unit-name verify stdout=%s", out.String())
	}
	if strings.Contains(errb.String(), "absolute path") {
		t.Fatalf("cwd file was verified as a path: stderr=%s", errb.String())
	}

	out.Reset()
	errb.Reset()
	code = run([]string{"verify", "./ok.service"}, &out, &errb)
	if code != 0 {
		t.Fatalf("./ok.service path exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "ok.service: verified") {
		t.Fatalf("path verify stdout=%s", out.String())
	}

	out.Reset()
	errb.Reset()
	code = run([]string{"verify", "foo.service", "./ok.service"}, &out, &errb)
	if code != 2 {
		t.Fatalf("mixed args exit %d want 2; stdout=%s stderr=%s", code, out.String(), errb.String())
	}
	if !strings.Contains(errb.String(), "mixed") {
		t.Fatalf("mixed args stderr=%s", errb.String())
	}

	out.Reset()
	errb.Reset()
	code = run([]string{"verify", "--file", "ok.service"}, &out, &errb)
	if code != 0 {
		t.Fatalf("--file ok.service exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "ok.service: verified") {
		t.Fatalf("--file stdout=%s", out.String())
	}

	out.Reset()
	errb.Reset()
	code = run([]string{"verify", "-f", "foo.service"}, &out, &errb)
	if code != 1 {
		t.Fatalf("-f foo.service (invalid cwd file) exit %d want 1; stdout=%s stderr=%s", code, out.String(), errb.String())
	}
	if !strings.Contains(errb.String(), "absolute path") {
		t.Fatalf("-f should verify the cwd file as a path: stderr=%s", errb.String())
	}
}

func TestCLIVerifyUserFlagAfterVerb(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "userwatch.service"), []byte(`
[Service]
Type=oneshot
ExecStart=C:\Tools\run-once.exe
WorkingDirectory=C:\Tools
`), 0o644); err != nil {
		t.Fatal(err)
	}
	regHKCU := filepath.Join(dir, "userwatch.registry")
	if err := os.WriteFile(regHKCU, []byte(`
[Registry]
RegistryChanged=HKCU\Software\Example
`), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := run([]string{"verify", "--user", regHKCU}, &out, &errb)
	if code != 0 {
		t.Fatalf("verify --user path exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "userwatch.registry: verified") {
		t.Fatalf("stdout=%s", out.String())
	}
}

func TestExtractUserFlag(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args   []string
		user   bool
		target string
		rest   string
		bad    bool
	}{
		{args: []string{"--user", "status", "foo"}, user: true, rest: "status foo"},
		{args: []string{"status", "--user", "foo"}, user: true, rest: "status foo"},
		{args: []string{"status", "foo", "--user"}, user: true, rest: "status foo"},
		{args: []string{"status", "foo"}, rest: "status foo"},
		{args: []string{"--user=alice", "status"}, user: true, target: "alice", rest: "status"},
		{args: []string{"status", `--user=EXAMPLE\alice`, "--user=example\\ALICE"}, user: true, target: `EXAMPLE\alice`, rest: "status"},
		{args: []string{"--user=", "status"}, bad: true},
		{args: []string{"--user=alice", "--user=bob", "status"}, bad: true},
		{args: []string{"--user", "--user=alice", "status"}, bad: true},
	} {
		user, target, rest, err := extractUserFlag(tc.args)
		if tc.bad {
			if err == nil {
				t.Fatalf("%v: accepted", tc.args)
			}
			continue
		}
		if err != nil || user != tc.user || target != tc.target || strings.Join(rest, " ") != tc.rest {
			t.Fatalf("%v: user=%v target=%q rest=%v err=%v", tc.args, user, target, rest, err)
		}
	}
}

func TestCLIUserTargetDialsThatUsersManager(t *testing.T) {
	const sid = "S-1-5-21-1-2-3-1001"
	var looked, dialed []string
	serve := func(_ context.Context, sid string) (net.Conn, error) {
		dialed = append(dialed, sid)
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			protocol.ServeConn(context.Background(), server, protocol.HandlerFunc(func(_ context.Context, method string, _ json.RawMessage) (any, error) {
				if method != protocol.MethodStatus {
					return nil, protocol.ErrMethodNotFound(method)
				}
				return protocol.StatusResult{Machine: &protocol.MachineStatus{State: "running", UnitDirectory: `C:\Users\alice\AppData\Local\winunitd\units`}}, nil
			}), protocol.AllowLocalSystem)
		}()
		return client, nil
	}
	newCLI := func(out, errb *bytes.Buffer) *cli {
		return &cli{
			stdout: out, stderr: errb,
			dial:     func(context.Context) (net.Conn, error) { t.Fatal("system pipe dialed"); return nil, nil },
			userDial: func(context.Context) (net.Conn, error) { t.Fatal("caller's own pipe dialed"); return nil, nil },
			lookupSID: func(name string) (string, error) {
				looked = append(looked, name)
				return sid, nil
			},
			userSIDDial: serve,
		}
	}
	var out, errb bytes.Buffer
	if code := newCLI(&out, &errb).run([]string{`--user=EXAMPLE\alice`, "status"}); code != 0 {
		t.Fatalf("exit %d stderr=%s", code, errb.String())
	}
	if len(looked) != 1 || looked[0] != `EXAMPLE\alice` || len(dialed) != 1 || dialed[0] != sid {
		t.Fatalf("looked up %v, dialed %v", looked, dialed)
	}
	looked, dialed = nil, nil
	out.Reset()
	errb.Reset()
	if code := newCLI(&out, &errb).run([]string{"--user=" + sid, "status"}); code != 0 {
		t.Fatalf("by SID: exit %d stderr=%s", code, errb.String())
	}
	if len(looked) != 0 || len(dialed) != 1 || dialed[0] != sid {
		t.Fatalf("a SID target looked up %v, dialed %v", looked, dialed)
	}
	looked, dialed = nil, nil
	c := newCLI(&out, &errb)
	c.userTarget = "alice"
	for i := 0; i < 3; i++ {
		conn, err := c.targetUserDial(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
	}
	if len(looked) != 1 || len(dialed) != 3 {
		t.Fatalf("three dials looked up %v times", len(looked))
	}
	if !strings.Contains(out.String(), `UnitDirectory: C:\Users\alice\AppData\Local\winunitd\units`) {
		t.Fatalf("status output: %s", out.String())
	}

	out.Reset()
	errb.Reset()
	if code := newCLI(&out, &errb).run([]string{"enable-linger", "--user=alice", "alice"}); code != 2 {
		t.Fatalf("linger with --user=: exit %d", code)
	}

	out.Reset()
	errb.Reset()
	c = newCLI(&out, &errb)
	c.userSIDDial = func(context.Context, string) (net.Conn, error) {
		return nil, &os.PathError{Op: "open", Path: protocol.UserPipeName(sid), Err: os.ErrNotExist}
	}
	if code := c.run([]string{"--user=alice", "status"}); code != 1 || !strings.Contains(errb.String(), "enable-linger") {
		t.Fatalf("no manager running: exit %d stderr=%s", code, errb.String())
	}
}

func TestIsExplicitPath(t *testing.T) {
	t.Parallel()
	for _, a := range []string{"foo.service", "FOO", "bar.timer"} {
		if isExplicitPath(a) {
			t.Fatalf("%q should be a unit name", a)
		}
	}
	for _, a := range []string{"./foo.service", `.\foo.service`, `C:\path\foo.service`, "/tmp/foo.service", `D:foo.service`} {
		if !isExplicitPath(a) {
			t.Fatalf("%q should be a path", a)
		}
	}
}

func TestCLIVerifyUnitNameOverPipe(t *testing.T) {
	_, dial, stop := startTestDaemon(t)
	defer stop()

	var out, errb bytes.Buffer
	code := runCLI([]string{"verify", "foo.service"}, &out, &errb, dial)
	if code != 0 {
		t.Fatalf("exit %d stdout=%s stderr=%s", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "foo.service: verified") {
		t.Fatalf("stdout=%s", out.String())
	}
}

func TestCLIStatusFOOEqualsFoo(t *testing.T) {
	_, dial, stop := startTestDaemon(t)
	defer stop()

	var out, errb bytes.Buffer
	code := runCLI([]string{"status", "FOO"}, &out, &errb, dial)
	if code != 3 {
		t.Fatalf("FOO exit %d want 3 (inactive); stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "foo.service") {
		t.Fatalf("FOO stdout=%s", out.String())
	}
	upper := out.String()

	out.Reset()
	errb.Reset()
	code = runCLI([]string{"status", "foo"}, &out, &errb, dial)
	if code != 3 {
		t.Fatalf("foo exit %d want 3 (inactive); stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "foo.service") {
		t.Fatalf("foo stdout=%s", out.String())
	}
	if !strings.Contains(upper, "Loaded:") || !strings.Contains(out.String(), "Loaded:") {
		t.Fatalf("status missing Loaded: upper=%s lower=%s", upper, out.String())
	}
}

func TestPrintStatusStartLimit(t *testing.T) {
	var out bytes.Buffer
	c := &cli{stdout: &out}
	code := c.printStatus(&protocol.StatusResult{Unit: &protocol.UnitStatus{
		Name:        "loop.service",
		LoadState:   "loaded",
		ActiveState: "failed",
		Reason:      "start-limit",
		Error:       "start-limit",
	}})
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	got := out.String()
	if !strings.Contains(got, "Active: failed") {
		t.Fatalf("missing failed: %s", got)
	}
	if !strings.Contains(got, "Reason: start-limit") {
		t.Fatalf("missing reason: %s", got)
	}
}

func TestPrintStatusRestartBudgetAndDaemonLog(t *testing.T) {
	remaining := 0
	var out bytes.Buffer
	c := &cli{stdout: &out}
	if code := c.printStatus(&protocol.StatusResult{Machine: &protocol.MachineStatus{
		State:                   "running",
		DaemonLogDroppedRecords: 2,
		DaemonLogErrors:         1,
		DaemonEvents:            []protocol.DaemonEvent{{Code: "daemon.open"}},
	}}); code != 0 {
		t.Fatalf("machine exit %d", code)
	}
	if code := c.printStatus(&protocol.StatusResult{Unit: &protocol.UnitStatus{
		Name: "loop.service", LoadState: "loaded", ActiveState: "failed",
		RestartBudget: &protocol.RestartBudget{Policy: "on-failure", Burst: 3, IntervalSec: 60, StartsInWindow: 3, Remaining: &remaining},
	}}); code != 0 {
		t.Fatalf("unit exit %d", code)
	}
	got := out.String()
	if !strings.Contains(got, "Daemon log: 2 dropped records") || !strings.Contains(got, "Daemon event: daemon.open") || !strings.Contains(got, "Restart budget: policy=on-failure burst=3 in-window=3 remaining=0 interval=60s") {
		t.Fatalf("status text = %s", got)
	}
}

func TestPrintStatusTerminationUncertain(t *testing.T) {
	var out bytes.Buffer
	c := &cli{stdout: &out}
	c.printStatus(&protocol.StatusResult{Unit: &protocol.UnitStatus{Name: "work.path", ActiveState: "deactivating", SubState: "stop", TerminationUncertain: true}})
	if !strings.Contains(out.String(), "Substate: stop") || !strings.Contains(out.String(), "Termination: unconfirmed; retry stop") {
		t.Fatal(out.String())
	}
}

func TestPrintStatusResourceLimit(t *testing.T) {
	var out bytes.Buffer
	c := &cli{stdout: &out}
	code := c.printStatus(&protocol.StatusResult{Unit: &protocol.UnitStatus{
		Name:        "cap.service",
		LoadState:   "loaded",
		ActiveState: "failed",
		Reason:      "resource-limit",
		Error:       "resource-limit",
	}})
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	got := out.String()
	if !strings.Contains(got, "Active: failed") {
		t.Fatalf("missing failed: %s", got)
	}
	if !strings.Contains(got, "Reason: resource-limit") {
		t.Fatalf("missing reason: %s", got)
	}
}

func TestPrintStatusCPULimits(t *testing.T) {
	var out bytes.Buffer
	c := &cli{stdout: &out}
	code := c.printStatus(&protocol.StatusResult{Unit: &protocol.UnitStatus{
		Name:        "cpu.service",
		LoadState:   "loaded",
		ActiveState: "active",
		CPUWeight:   50,
		IoPriority:  "low",
	}})
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	got := out.String()
	if !strings.Contains(got, "CPUWeight: 50") {
		t.Fatalf("missing CPUWeight: %s", got)
	}
	if !strings.Contains(got, "IoPriority: low") {
		t.Fatalf("missing IoPriority: %s", got)
	}

	out.Reset()
	code = c.printStatus(&protocol.StatusResult{Unit: &protocol.UnitStatus{
		Name:        "quota.service",
		LoadState:   "loaded",
		ActiveState: "active",
		CPUQuota:    25,
	}})
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	got = out.String()
	if !strings.Contains(got, "CPUQuota: 25%") {
		t.Fatalf("missing CPUQuota: %s", got)
	}
}

func TestPrintStatusSignalEquivalent(t *testing.T) {
	var out bytes.Buffer
	c := &cli{stdout: &out}
	code := c.printStatus(&protocol.StatusResult{Unit: &protocol.UnitStatus{
		Name:        "crash.service",
		LoadState:   "loaded",
		ActiveState: "failed",
		Reason:      "signal-equivalent",
		Error:       "signal-equivalent: exit status 3221225477",
	}})
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	got := out.String()
	if !strings.Contains(got, "Active: failed") {
		t.Fatalf("missing failed: %s", got)
	}
	if !strings.Contains(got, "Reason: signal-equivalent") {
		t.Fatalf("missing reason: %s", got)
	}
	if !strings.Contains(got, "Error: signal-equivalent: exit status 3221225477") {
		t.Fatalf("missing ExitStatus: %s", got)
	}
}

func TestCLIDoesNotParseCLIAsAPI(t *testing.T) {
	// The CLI is a client of the versioned RPC. A raw protocol call must
	// succeed without involving winctl output.
	_, dial, stop := startTestDaemon(t)
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dial(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := protocol.NewClient(conn)
	got, err := client.ListUnits(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Units) == 0 {
		t.Fatal("expected units from RPC")
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var decoded protocol.ListUnitsResult
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Units[0].Name != got.Units[0].Name {
		t.Fatalf("round trip = %+v", decoded)
	}
}

func startTestDaemon(t *testing.T) (*manager.Manager, func(context.Context) (net.Conn, error), func()) {
	t.Helper()
	return startTestDaemonUnit(t, `
[Unit]
Description=Foo
[Service]
ExecStart=C:\Tools\foo.exe
WorkingDirectory=C:\Tools
`, runtimetest.Launcher())
}

func startTestDaemonUnit(t *testing.T, unitBody string, launch runtime.Launcher) (*manager.Manager, func(context.Context) (net.Conn, error), func()) {
	t.Helper()
	dir := t.TempDir()
	units := filepath.Join(dir, "units")
	if err := os.MkdirAll(units, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(units, "foo.service"), []byte(unitBody), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := manager.New(manager.Config{BaseDir: dir, Launch: launch})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Reload(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { errc <- protocol.Serve(ctx, lis, m, protocol.AllowAdmin) }()
	dial := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, lis.Addr().Network(), lis.Addr().String())
	}
	stop := func() {
		_, _ = m.Stop("foo")
		m.Close()
		cancel()
		_ = lis.Close()
		select {
		case <-errc:
		case <-time.After(2 * time.Second):
		}
	}
	return m, dial, stop
}

func TestCLIEnableLingerUsesSystemPipe(t *testing.T) {
	m, _, stop := startTestDaemon(t)
	defer stop()

	dir := t.TempDir()
	h := manager.NewUserHost(manager.UserHostConfig{
		Admission:      manager.UserAdmission{Mode: "unit-files"},
		ProbeUserUnits: func(*runtime.UserToken) (bool, error) { return true, nil },
		Exe:            "winunitd-test",
		LingerDir:      dir,
		QueryToken: func(sessionID uint32) (*runtime.UserToken, error) {
			return nil, runtime.ErrNoUserToken
		},
		Start: func(spec runtime.UserManagerSpec) (runtime.UserManagerProc, error) {
			p := &cliFakeMgr{sid: spec.SID}
			p.alive.Store(true)
			return p, nil
		},
		Sessions: func() ([]uint32, error) { return nil, nil },
		Lookup: func(name string) (runtime.UserInfo, error) {
			return runtime.UserInfo{SID: "S-1-5-21-1-2-3-1001", Username: "alice", Domain: "TEST", Profile: `C:\Users\alice`}, nil
		},
		LingerToken: func(rec runtime.LingerRecord) (*runtime.UserToken, error) {
			return &runtime.UserToken{Info: runtime.UserInfo{SID: rec.SID, Username: "alice", Domain: "TEST", Profile: `C:\Users\alice`}}, nil
		},
	})
	t.Cleanup(h.Close)

	ctrl := &manager.Control{Units: m, Users: h}
	ctx, cancel := context.WithCancel(context.Background())
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { errc <- protocol.Serve(ctx, lis, ctrl, protocol.AllowAdmin) }()
	lingerDial := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, lis.Addr().Network(), lis.Addr().String())
	}
	defer func() {
		cancel()
		_ = lis.Close()
		select {
		case <-errc:
		case <-time.After(2 * time.Second):
		}
	}()

	var out, errb bytes.Buffer
	code := runCLI([]string{"enable-linger", "alice"}, &out, &errb, lingerDial)
	if code != 0 {
		t.Fatalf("exit %d stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "lingering") {
		t.Fatalf("stdout=%s", out.String())
	}
	if !h.Alive("S-1-5-21-1-2-3-1001") {
		t.Fatal("manager should start at enable-linger")
	}

	out.Reset()
	errb.Reset()
	code = runCLIUser([]string{"--user", "enable-linger", "alice"}, &out, &errb, lingerDial, lingerDial)
	if code != 2 {
		t.Fatalf("--user enable-linger exit %d want 2; stderr=%s", code, errb.String())
	}
	if !strings.Contains(errb.String(), "system pipe") {
		t.Fatalf("stderr=%s", errb.String())
	}

	out.Reset()
	errb.Reset()
	code = runCLI([]string{"disable-linger", "alice"}, &out, &errb, lingerDial)
	if code != 0 {
		t.Fatalf("disable exit %d stderr=%s", code, errb.String())
	}
}

func TestCLIEnableLingerNonAdminDenied(t *testing.T) {
	m, _, stop := startTestDaemon(t)
	defer stop()
	dir := t.TempDir()
	h := manager.NewUserHost(manager.UserHostConfig{
		Admission:      manager.UserAdmission{Mode: "unit-files"},
		ProbeUserUnits: func(*runtime.UserToken) (bool, error) { return true, nil },
		Exe:            "winunitd-test",
		LingerDir:      dir,
		Start: func(spec runtime.UserManagerSpec) (runtime.UserManagerProc, error) {
			t.Fatal("must not start")
			return nil, nil
		},
		Lookup: func(name string) (runtime.UserInfo, error) {
			return runtime.UserInfo{SID: "S-1-5-21-1-2-3-1001", Username: "alice", Domain: "TEST"}, nil
		},
	})
	t.Cleanup(h.Close)
	ctrl := &manager.Control{Units: m, Users: h}
	ctx, cancel := context.WithCancel(context.Background())
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { errc <- protocol.Serve(ctx, lis, ctrl, protocol.AllowOwner) }()
	dial := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, lis.Addr().Network(), lis.Addr().String())
	}
	defer func() {
		cancel()
		_ = lis.Close()
		select {
		case <-errc:
		case <-time.After(2 * time.Second):
		}
	}()

	var out, errb bytes.Buffer
	code := runCLI([]string{"enable-linger", "alice"}, &out, &errb, dial)
	if code == 0 {
		t.Fatal("non-admin enable-linger must fail closed")
	}
	if !strings.Contains(errb.String(), "access denied") && !strings.Contains(errb.String(), "permission") {
		t.Fatalf("stderr=%s", errb.String())
	}
}

type cliFakeMgr struct {
	sid   string
	alive atomic.Bool
}

func (p *cliFakeMgr) PID() int    { return 1 }
func (p *cliFakeMgr) SID() string { return p.sid }
func (p *cliFakeMgr) Alive() bool { return p.alive.Load() }
func (p *cliFakeMgr) Kill() error { p.alive.Store(false); return nil }
func (p *cliFakeMgr) Wait(ctx context.Context) error {
	_ = ctx
	return nil
}

func TestPrintUserManagerLaunchMode(t *testing.T) {
	var out bytes.Buffer
	c := &cli{stdout: &out}
	c.printStatus(&protocol.StatusResult{Machine: &protocol.MachineStatus{State: "running", UserManagers: 1, UserInstances: []protocol.UserManagerStatus{{SID: "S-1-5-21-1-2-3-1001", Mode: "headless-s4u", State: "running", PID: 42, InteractiveSessions: 1}}}})
	for _, part := range []string{"mode=headless-s4u", "session=0", "pid=42", "interactive sessions=1"} {
		if !strings.Contains(out.String(), part) {
			t.Fatalf("missing %q in %s", part, out.String())
		}
	}
}

func TestPrintStatusAdmissionHold(t *testing.T) {
	var out bytes.Buffer
	c := &cli{stdout: &out}
	hold := "below compatibility floor: version 0.1.0-alpha is below 0.2.0"
	if code := c.printStatus(&protocol.StatusResult{Machine: &protocol.MachineStatus{State: "running", AdmissionHold: hold}}); code != 0 {
		t.Fatalf("machine exit %d", code)
	}
	if !strings.Contains(out.String(), "  AdmissionHold: "+hold+"\n") {
		t.Fatalf("hold not printed: %s", out.String())
	}
	out.Reset()
	c.printStatus(&protocol.StatusResult{Machine: &protocol.MachineStatus{State: "running"}})
	if strings.Contains(out.String(), "AdmissionHold") {
		t.Fatalf("unheld status printed a hold: %s", out.String())
	}
}

// An administrator who types winctl status after a restart sees that something
// is wrong, which unit it is, and why.
func TestCLIReportsBrokenUnits(t *testing.T) {
	dir := t.TempDir()
	units := filepath.Join(dir, "units")
	if err := os.MkdirAll(units, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(units, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const work = "[Service]\nExecStart=C:\\Tools\\work.exe\n"
	write("good.service", "[Unit]\nDescription=Good\n"+work)
	write("typo.service", "[Service]\nExecStrat=C:\\Tools\\typo.exe\n")
	write("app.service", "[Unit]\nDescription=App\nRequires=db.service\n"+work)
	m, err := manager.New(manager.Config{BaseDir: dir, Launch: runtimetest.Launcher()})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if _, err := m.Reload(); err != nil {
		t.Fatal(err)
	}
	dial := func(context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			protocol.ServeConn(context.Background(), server, m, protocol.AllowAdmin)
		}()
		return client, nil
	}
	winctl := func(wantCode int, args ...string) (string, string) {
		t.Helper()
		var out, errb bytes.Buffer
		if code := runCLI(args, &out, &errb, dial); code != wantCode {
			t.Fatalf("%v: exit %d, want %d\n%s%s", args, code, wantCode, out.String(), errb.String())
		}
		t.Logf("winctl %s\n%s%s", strings.Join(args, " "), out.String(), errb.String())
		return out.String(), errb.String()
	}
	expect := func(text string, lines ...string) {
		t.Helper()
		for _, line := range lines {
			if !strings.Contains(text, line+"\n") {
				t.Errorf("no line %q in:\n%s", line, text)
			}
		}
	}
	const typo = `unknown directive "ExecStrat" in section [Service] at line 2 (and 1 more error)`

	out, _ := winctl(0, "status")
	expect(out, "  State: degraded", "  ConfigIssue: app.service: requires missing db.service", "  ConfigIssue: typo.service: "+typo)
	out, _ = winctl(0, "list-units")
	expect(out,
		"app.service                  loaded   inactive     no       -        ConfigError: requires missing db.service",
		"good.service                 loaded   inactive     no       -        Good",
		"typo.service                 error    failed       no       -        ConfigError: "+typo)
	out, _ = winctl(3, "status", "typo")
	expect(out, "     Active: failed", "     Reason: configuration", "      Error: "+typo)
	out, _ = winctl(3, "status", "app")
	expect(out, "ConfigError: requires missing db.service")
	winctl(4, "status", "unknown")
	winctl(1, "start", "typo")

	out, errText := winctl(1, "daemon-reload")
	expect(errText, "Reload rejected. Previous configuration retained.")
	if out != "" || !strings.Contains(errText, "typo.service:2: error: unknown directive") {
		t.Errorf("rejected reload: stdout %q, stderr %q", out, errText)
	}
	out, _ = winctl(0, "status")
	expect(out, "  ConfigError: reload rejected: typo.service: "+typo)

	write("typo.service", work)
	write("db.service", work)
	out, _ = winctl(0, "daemon-reload")
	expect(out, "Reloaded 7 units.")
	out, _ = winctl(0, "status")
	expect(out, "  State: running")
	if strings.Contains(out, "ConfigError") || strings.Contains(out, "ConfigIssue") {
		t.Errorf("problem still reported after repair:\n%s", out)
	}
}

func TestPrintStatusTellsWhatHappened(t *testing.T) {
	stamp := time.Date(2026, 3, 4, 5, 6, 7, 0, time.Local)
	code := uint32(42)
	print := func(st *protocol.StatusResult) string {
		var out bytes.Buffer
		(&cli{stdout: &out}).printStatus(st)
		return out.String()
	}
	machine := print(&protocol.StatusResult{Machine: &protocol.MachineStatus{
		State: "running",
		DaemonEvents: []protocol.DaemonEvent{{
			Timestamp: stamp.UTC().Format(time.RFC3339Nano), Code: "configuration.warning", Unit: "work.service",
			Reason: "listen 127.0.0.1:8080: address in use",
		}},
		UserAdmissionError:         "unexpected end of JSON input",
		UserSessionFailures:        []protocol.UserSessionFailure{{SessionID: 3, Stage: "token-profile", Error: "access is denied"}},
		OmittedUserSessionFailures: 2,
	}})
	unit := print(&protocol.StatusResult{Unit: &protocol.UnitStatus{
		Name: "work.service", ActiveState: "active",
		StartedAt: stamp.UTC().Format(time.RFC3339Nano), LastExitAt: stamp.UTC().Format(time.RFC3339Nano),
		LastExitCode: &code, LastExitReason: "resource-limit",
		LogDroppedRecords: 1, LogDroppedBytes: 9, LogStorageErrors: 2, LogLastStorageError: "disk full",
	}})
	for _, want := range []string{
		"  Daemon event: 2026-03-04 05:06:07 configuration.warning work.service: listen 127.0.0.1:8080: address in use\n",
		"  UserAdmissionError: unexpected end of JSON input\n",
		"  User manager not started: session 3: token-profile: access is denied\n",
		"  User manager not started: 2 more sessions\n",
		"    Started: 2026-03-04 05:06:07\n   Restarts: 0\n",
		"  Last exit: 2026-03-04 05:06:07; resource-limit; exit status 42\n",
		"    Journal: 1 dropped records, 9 dropped bytes, 2 storage errors (manager lifetime)\nJournal error: disk full\n",
	} {
		if !strings.Contains(machine+unit, want) {
			t.Errorf("status lacks %q:\n%s%s", want, machine, unit)
		}
	}

	// A unit that never got a process has restarts, and a program of ExecStop=
	// has a code of its own.
	unit = print(&protocol.StatusResult{Unit: &protocol.UnitStatus{Name: "work.service", ActiveState: "activating", Restarts: 14}}) +
		print(&protocol.StatusResult{Unit: &protocol.UnitStatus{
			Name: "work.service", ActiveState: "failed", LastExitAt: stamp.UTC().Format(time.RFC3339Nano),
			LastExitCode: &code, LastExitReason: "stopped by request; ExecStop: exit status 27",
		}})
	for _, want := range []string{"   Restarts: 14\n", "; ExecStop: exit status 27; exit status 42\n"} {
		if !strings.Contains(unit, want) {
			t.Errorf("status lacks %q:\n%s", want, unit)
		}
	}

	// A manager before 0.6.4 does not send these fields.
	old := print(&protocol.StatusResult{Machine: &protocol.MachineStatus{State: "running"}}) +
		print(&protocol.StatusResult{Unit: &protocol.UnitStatus{Name: "work.service", ActiveState: "active", MainPID: 42}})
	for _, unwanted := range []string{"Started", "Restarts", "Last exit", "Journal", "UserAdmissionError", "not started"} {
		if strings.Contains(old, unwanted) {
			t.Errorf("status of an older manager has %q:\n%s", unwanted, old)
		}
	}
}

func TestPrintFailedTimerActivation(t *testing.T) {
	const at, reason = "2026-12-24T10:00:00Z", "unit \"work.service\" not found"
	var out bytes.Buffer
	c := &cli{stdout: &out}
	c.printStatus(&protocol.StatusResult{Unit: &protocol.UnitStatus{Name: "work.timer", ActiveState: "active", TimerLastFailure: reason, TimerLastFailureAt: at}})
	c.printListTimers(&protocol.ListTimersResult{Timers: []protocol.TimerStatus{{Name: "work.timer", ActiveState: "active", TimerLastFailure: reason, TimerLastFailureAt: at}}})
	want := "ast activation failed: " + localTime(at) + "; " + reason + "\n"
	if got := out.String(); !strings.Contains(got, "\nL"+want) || !strings.Contains(got, "\n  l"+want) {
		t.Fatalf("output:\n%s", got)
	}
}
