package manager

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/journal"
	"github.com/PLN/winunitd/internal/protocol"
)

const plainService = "[Service]\nExecStart=C:\\Tools\\work.exe\n"

// startedManager is what a restart of the service does: a new manager over the
// unit files and enable links on disk loads them and boots.
func startedManager(t *testing.T, files map[string]string, enabled ...string) (*Manager, *fakeLauncher) {
	t.Helper()
	launch := &fakeLauncher{}
	m, err := New(Config{BaseDir: t.TempDir(), Launch: launch})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopAll(m) })
	links := filepath.Join(m.cfg.EnabledDir(), DefaultTarget)
	for _, dir := range []string{m.cfg.UnitsDir(), links} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range files {
		writeUnit(t, m.cfg.UnitsDir(), name, body)
	}
	for _, name := range enabled {
		writeUnit(t, links, name, name+"\n")
	}
	if _, err := m.Reload(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Boot(context.Background()); err != nil {
		t.Fatalf("boot: %v", err)
	}
	return m, launch
}

func startedUnits(l *fakeLauncher) []string {
	var names []string
	for _, spec := range l.specs() {
		names = append(names, spec.Unit)
	}
	slices.Sort(names)
	return names
}

func machineStatus(t *testing.T, m *Manager) *protocol.MachineStatus {
	t.Helper()
	st, err := m.Status("")
	if err != nil {
		t.Fatal(err)
	}
	return st.Machine
}

func issueReasons(ms *protocol.MachineStatus) map[string]string {
	reasons := make(map[string]string)
	for _, issue := range ms.ConfigIssues {
		reasons[issue.Unit] = issue.Reason
	}
	return reasons
}

func TestBootStartsEveryUnitThatCanRun(t *testing.T) {
	files := map[string]string{
		"good.service":        plainService,
		"typo.service":        "[Service]\nExecStrat=C:\\Tools\\typo.exe\n",
		"loop-a.service":      "[Unit]\nAfter=loop-b.service\n" + plainService,
		"loop-b.service":      "[Unit]\nAfter=loop-a.service loop-c.service\n" + plainService,
		"loop-c.service":      "[Unit]\nAfter=loop-b.service\n" + plainService,
		"after-loop.service":  "[Unit]\nAfter=loop-a.service\n" + plainService,
		"weak.service":        "[Unit]\nWants=typo.service chain.service\nAfter=typo.service\n" + plainService,
		"chain.service":       "[Unit]\nRequires=link.service\n" + plainService,
		"link.service":        "[Unit]\nBindsTo=gone.service\n" + plainService,
		"needs-typo.service":  "[Unit]\nRequires=typo.service\n" + plainService,
		"typo.timer":          "[Timer]\nOnBootSec=1h\n",
		"needs-timer.service": "[Unit]\nRequires=typo.timer\n" + plainService,
	}
	m, launch := startedManager(t, files, slices.Collect(maps.Keys(files))...)

	if got, want := startedUnits(launch), []string{"after-loop.service", "good.service", "needs-timer.service", "weak.service"}; !slices.Equal(got, want) {
		t.Fatalf("started %v, want %v", got, want)
	}
	const typo = `unknown directive "ExecStrat" in section [Service] at line 2 (and 1 more error)`
	want := map[string]string{
		"typo.service":       typo,
		"loop-a.service":     "ordering cycle with loop-b.service",
		"loop-b.service":     "ordering cycle with loop-a.service",
		"loop-c.service":     "ordering cycle with loop-b.service",
		"chain.service":      "requires link.service, which cannot start",
		"link.service":       "binds to missing gone.service",
		"needs-typo.service": "requires typo.service, which has a configuration error",
		"typo.timer":         "activates typo.service, which has a configuration error",
	}
	ms := machineStatus(t, m)
	if got := issueReasons(ms); ms.State != "degraded" || !maps.Equal(got, want) {
		t.Fatalf("state %s, issues %v", ms.State, got)
	}
	// As before, a timer without a usable service is armed; it is only reported.
	if st, err := m.Status("typo.timer"); err != nil || st.Unit.ActiveState != "active" {
		t.Fatalf("timer: %+v, %v", st, err)
	}
	list, err := m.ListUnits()
	if err != nil {
		t.Fatal(err)
	}
	listed := make(map[string]string)
	for _, u := range list.Units {
		if u.ConfigError != "" {
			listed[u.Name] = u.ConfigError
		}
	}
	if !maps.Equal(listed, want) {
		t.Fatalf("list-units reasons %v", listed)
	}
	st, err := m.Status("typo")
	if err != nil || st.Unit.LoadState != "error" || st.Unit.ActiveState != "failed" || st.Unit.Reason != "configuration" || st.Unit.Error != typo || !st.Unit.Enabled {
		t.Fatalf("status of a skipped unit: %+v, %v", st, err)
	}
	if err := os.Remove(m.cfg.EnabledPath(DefaultTarget, "typo.service")); err != nil {
		t.Fatal(err)
	}
	for action, do := range map[string]func() error{
		"start":   func() error { _, err := m.Start(context.Background(), "typo"); return err },
		"restart": func() error { _, err := m.Restart(context.Background(), "typo"); return err },
		"enable":  func() error { _, err := m.Enable("typo"); return err },
	} {
		if err := do(); err == nil || !strings.Contains(err.Error(), "ExecStrat") || !strings.Contains(err.Error(), "daemon-reload") {
			t.Fatalf("%s of a skipped unit: %v", action, err)
		}
	}
	if _, err := os.Stat(m.cfg.EnabledPath(DefaultTarget, "typo.service")); !os.IsNotExist(err) {
		t.Fatalf("a refused enable wrote a link: %v", err)
	}
	if _, err := m.Start(context.Background(), "unknown"); protocolCodeOf(err) != protocol.CodeNotFound {
		t.Fatalf("unknown unit: %v", err)
	}

	// A reload is still all or nothing, and a rejected one changes nothing.
	revision := ms.ConfigRevision
	if r, err := m.Reload(); err != nil || len(r.Errors) == 0 || r.ConfigRevision != revision {
		t.Fatalf("reload with a broken file: %+v, %v", r, err)
	}
	ms = machineStatus(t, m)
	if ms.ConfigRevision != revision || !maps.Equal(issueReasons(ms), want) || !strings.HasPrefix(ms.ConfigError, "reload rejected: typo.service: unknown directive") {
		t.Fatalf("rejected reload: %+v", ms)
	}

	// Repairing the files clears the report. The units are started explicitly.
	for _, name := range []string{"typo.service", "loop-b.service", "gone.service"} {
		writeUnit(t, m.cfg.UnitsDir(), name, plainService)
	}
	if r, err := m.Reload(); err != nil || len(r.Errors) != 0 || r.Cycle != "" {
		t.Fatalf("repaired reload: %+v, %v", r, err)
	}
	if ms = machineStatus(t, m); ms.State != "running" || ms.ConfigError != "" || len(ms.ConfigIssues) != 0 {
		t.Fatalf("after repair: %+v", ms)
	}
	if got := startedUnits(launch); len(got) != 4 {
		t.Fatalf("reload started units: %v", got)
	}
	if _, err := m.Start(context.Background(), "chain"); err != nil {
		t.Fatalf("start after repair: %v", err)
	}
}

func protocolCodeOf(err error) string {
	if pe, ok := err.(*protocol.Error); ok {
		return pe.Code
	}
	return ""
}

// An update that adds files one by one, with a reload in between, must work.
func TestLiveReloadAcceptsAndReportsMissingRequirement(t *testing.T) {
	m := testManager(t, map[string]string{"good.service": plainService})
	writeUnit(t, m.cfg.UnitsDir(), "app.service", "[Unit]\nRequires=db.service\n"+plainService)
	if r, err := m.Reload(); err != nil || len(r.Errors) != 0 {
		t.Fatalf("reload: %+v, %v", r, err)
	}
	ms := machineStatus(t, m)
	if ms.State != "degraded" || ms.ConfigError != "" || !maps.Equal(issueReasons(ms), map[string]string{"app.service": "requires missing db.service"}) {
		t.Fatalf("missing requirement: %+v", ms)
	}
	st, err := m.Status("app")
	if err != nil || st.Unit.LoadState != "loaded" || st.Unit.ActiveState != "inactive" || st.Unit.ConfigError != "requires missing db.service" {
		t.Fatalf("unit status: %+v, %v", st, err)
	}
	if _, err := m.Start(context.Background(), "app"); err == nil || !strings.Contains(err.Error(), "db.service") {
		t.Fatalf("explicit start: %v", err)
	}
	// Enabling it rebuilds the graph, which must not put it back into boot.
	if _, err := m.Enable("app"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Boot(context.Background()); err != nil {
		t.Fatalf("boot with an enabled unusable unit: %v", err)
	}
	writeUnit(t, m.cfg.UnitsDir(), "db.service", plainService)
	if _, err := m.Reload(); err != nil {
		t.Fatal(err)
	}
	if ms := machineStatus(t, m); ms.State != "running" || len(ms.ConfigIssues) != 0 {
		t.Fatalf("after adding the requirement: %+v", ms)
	}
	if _, err := m.Start(context.Background(), "app"); err != nil {
		t.Fatal(err)
	}
}

func TestBootWithBrokenDefaultTarget(t *testing.T) {
	for name, tc := range map[string]struct{ body, reason string }{
		"typo":  {"[Unit]\nWnats=good.service\n", "unknown directive"},
		"cycle": {"[Unit]\nAfter=loop.service\n", "ordering cycle with loop.service"},
	} {
		t.Run(name, func(t *testing.T) {
			m, launch := startedManager(t, map[string]string{
				DefaultTarget:  tc.body,
				"good.service": plainService,
				"loop.service": "[Unit]\nAfter=default.target\n" + plainService,
			}, "good.service")
			if got := startedUnits(launch); !slices.Equal(got, []string{"good.service"}) {
				t.Fatalf("started %v", got)
			}
			st, err := m.Status(DefaultTarget)
			if err != nil || st.Unit.ActiveState != "active" || !strings.HasPrefix(st.Unit.ConfigError, tc.reason) || !strings.Contains(st.Unit.ConfigError, "built-in target") {
				t.Fatalf("built-in target: %+v, %v", st, err)
			}
			if ms := machineStatus(t, m); ms.State != "degraded" || issueReasons(ms)[DefaultTarget] != st.Unit.ConfigError {
				t.Fatalf("machine: %+v", ms)
			}
		})
	}
}

func TestBootFailsWithReasonWhenDefaultTargetMissesRequirement(t *testing.T) {
	m := testManager(t, map[string]string{DefaultTarget: "[Unit]\nRequires=gone.service\n"})
	if _, err := m.Boot(context.Background()); err == nil || !strings.Contains(err.Error(), "requires missing gone.service") {
		t.Fatalf("boot: %v", err)
	}
}

func TestGraphicalSessionStartsWithoutUnusableUnit(t *testing.T) {
	m, launch := userTestManager(t, func() bool { return true }, map[string]string{
		"good.service": "[Install]\nWantedBy=graphical-session.target\n" + plainService,
		"app.service":  "[Unit]\nRequires=gone.service\n[Install]\nWantedBy=graphical-session.target\n" + plainService,
	})
	for _, name := range []string{"good", "app"} {
		if _, err := m.Enable(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.SyncGraphicalSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := startedUnits(launch); !slices.Equal(got, []string{"good.service"}) {
		t.Fatalf("started %v", got)
	}
}

// A removed unit stays in the full graph while it runs. Its Wants= and
// Requires= must not take part in the next graphical session.
func TestGraphicalSessionIgnoresRemovedRunningUnit(t *testing.T) {
	const wanted = "[Install]\nWantedBy=graphical-session.target\n" + plainService
	signedIn := true
	m, launch := userTestManager(t, func() bool { return signedIn }, map[string]string{
		"good.service":   wanted,
		"old.service":    "[Unit]\nRequires=prepare.target\n" + wanted,
		"prepare.target": "[Unit]\nDescription=Prepare\n",
	})
	for _, name := range []string{"good", "old"} {
		if _, err := m.Enable(name); err != nil {
			t.Fatal(err)
		}
	}
	for _, signedIn = range []bool{true, false} {
		if err := m.SyncGraphicalSession(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Stop("good"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Stop("prepare.target"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(context.Background(), "old"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"old.service", "prepare.target"} {
		if err := os.Remove(filepath.Join(m.cfg.UnitsDir(), name)); err != nil {
			t.Fatal(err)
		}
	}
	before := len(launch.specs())
	if _, err := m.Reload(); err != nil {
		t.Fatal(err)
	}
	signedIn = true
	if err := m.SyncGraphicalSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	if specs := launch.specs()[before:]; len(specs) != 1 || specs[0].Unit != "good.service" {
		t.Fatalf("started %+v", specs)
	}
}

// An explicit start must not report the success of a boot that left units out.
func TestExplicitStartDoesNotJoinPartialBoot(t *testing.T) {
	adapter := &pausedReloadSCM{SCM: newFakeSCM("example-worker"), entered: make(chan struct{}), release: make(chan struct{})}
	m := managerWithSCM(t, &fakeLauncher{}, adapter, map[string]string{
		DefaultTarget:  "[Unit]\nWants=slow.service app.service\n",
		"slow.service": "[Service]\nType=scm\nServiceName=example-worker\n",
		"app.service":  "[Unit]\nRequires=db.service\n" + plainService,
	})
	booted := make(chan error, 1)
	go func() { _, err := m.Boot(context.Background()); booted <- err }()
	select {
	case <-adapter.entered:
	case <-time.After(2 * time.Second):
		t.Error("boot did not start the slow unit")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := m.Start(ctx, DefaultTarget); err == nil || !strings.Contains(err.Error(), "db.service") {
		t.Errorf("explicit start during boot: %v", err)
	}
	close(adapter.release)
	if err := <-booted; err != nil {
		t.Fatalf("boot: %v", err)
	}
}

func TestUnreadableConfigurationIsReportedAndStartsNothing(t *testing.T) {
	m, err := New(Config{BaseDir: t.TempDir(), Launch: &fakeLauncher{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopAll(m) })
	writeUnit(t, m.cfg.BaseDir, filepath.Base(m.cfg.UnitsDir()), "not a directory")
	if _, err := m.Reload(); err == nil {
		t.Fatal("unreadable unit directory accepted")
	}
	if ms := machineStatus(t, m); ms.State != "degraded" || !strings.HasPrefix(ms.ConfigError, "no units loaded: ") || ms.UnitsLoaded != 0 {
		t.Fatalf("machine: %+v", ms)
	}
	// The first load is over: from here a broken file rejects the reload.
	if err := os.Remove(m.cfg.UnitsDir()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(m.cfg.UnitsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	writeUnit(t, m.cfg.UnitsDir(), "typo.service", "[Service]\nExecStrat=C:\\Tools\\typo.exe\n")
	writeUnit(t, m.cfg.UnitsDir(), "good.service", plainService)
	if r, err := m.Reload(); err != nil || len(r.Errors) == 0 || r.ConfigRevision != "" {
		t.Fatalf("reload: %+v, %v", r, err)
	}
	if ms := machineStatus(t, m); ms.UnitsLoaded != 0 || ms.State != "degraded" {
		t.Fatalf("machine: %+v", ms)
	}
}

func TestManyBrokenUnitsAreCountedInTheDaemonLog(t *testing.T) {
	files := make(map[string]string)
	for i := range 40 {
		files[fmt.Sprintf("bad%02d.service", i)] = "[Service]\nExecStrat=C:\\Tools\\typo.exe\n"
	}
	m, _ := startedManager(t, files)
	if ms := machineStatus(t, m); len(ms.ConfigIssues) != 40 {
		t.Fatalf("status lists %d units", len(ms.ConfigIssues))
	}
	waitCond(t, func() bool {
		data, err := os.ReadFile(journal.DaemonLogPath(m.cfg.BaseDir))
		return err == nil && strings.Contains(string(data), "24 more units with a configuration problem")
	})
	data, err := os.ReadFile(journal.DaemonLogPath(m.cfg.BaseDir))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(data), journal.DaemonEventConfigurationWarning); n != maxConfigWarnings+1 {
		t.Fatalf("%d records", n)
	}
	if stats := m.daemonLog.Stats(); stats.DroppedRecords != 0 {
		t.Fatalf("dropped %d records", stats.DroppedRecords)
	}
}

// The daemon log and the event drop some texts. A record keeps a reason anyway.
func TestConfigWarningReasonIsAlwaysAccepted(t *testing.T) {
	const fallback = "configuration error at line 4, see winctl status"
	for _, tc := range []struct{ name, reason, want string }{
		{"db.service", "requires missing db.service", "requires missing db.service"},
		{"backup.timer", `invalid OnCalendar "02:00:00" at line 4`, fallback},
		{"web.service", "invalid probe http://127.0.0.1/health at line 4", fallback},
	} {
		if got := configWarningReason(tc.name, tc.reason, fallback); got != tc.want {
			t.Errorf("%q: %q, want %q", tc.reason, got, tc.want)
		}
	}
	long := configWarningReason("db.service", strings.Repeat("é", 300), fallback)
	if _, ok := journal.PublicDetail("db.service " + long); !ok || !strings.HasPrefix(long, "é") {
		t.Fatalf("long reason: %q", long)
	}
}
