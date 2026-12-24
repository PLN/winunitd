package manager

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/journal"
	"github.com/PLN/winunitd/internal/runtime"
)

func TestStopPlansRetainInvocationMembershipAndOrdering(t *testing.T) {
	for _, action := range []string{"stop", "restart", "shutdown"} {
		t.Run(action, func(t *testing.T) {
			launch := &fakeLauncher{}
			worker := "[Service]\nExecStart=C:\\Tools\\worker.exe\n"
			m := managerWith(t, launch, map[string]string{
				"app.target":   "[Unit]\nDescription=Original group\n",
				"other.target": "[Unit]\nDescription=Replacement group\n",
				"web.service":  "[Unit]\nPartOf=app.target\nAfter=db.service\n" + worker,
				"db.service":   "[Unit]\nPartOf=app.target\n" + worker,
			})
			for _, name := range []string{"app.target", "db.service", "web.service"} {
				if _, err := m.Start(context.Background(), name); err != nil {
					t.Fatal(err)
				}
			}
			// The new revision both retargets participation and reverses ordering.
			// Existing invocations must still stop web before db in the original group.
			writeUnit(t, m.cfg.UnitsDir(), "web.service", "[Unit]\nPartOf=other.target\n"+worker)
			writeUnit(t, m.cfg.UnitsDir(), "db.service", "[Unit]\nPartOf=other.target\nAfter=web.service\n"+worker)
			if _, err := m.Reload(); err != nil {
				t.Fatal(err)
			}
			var err error
			switch action {
			case "stop":
				_, err = m.Stop("app.target")
			case "restart":
				_, err = m.Restart(context.Background(), "app.target")
			case "shutdown":
				err = m.Shutdown(context.Background())
			}
			if err != nil {
				t.Fatal(err)
			}
			got := launch.stopped()
			if len(got) != 2 || got[0] != "web.service" || got[1] != "db.service" {
				t.Fatalf("captured stop order: %v", got)
			}
			want := core.Inactive
			if action == "restart" {
				want = core.Active
			}
			for _, name := range []string{"web.service", "db.service"} {
				assertState(t, m, name, want)
			}
			if action == "restart" {
				if _, err := m.Stop("app.target"); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"web.service", "db.service"} {
					assertState(t, m, name, core.Active)
				}
				if _, err := m.Stop("other.target"); err != nil {
					t.Fatal(err)
				}
				got = launch.stopped()
				if len(got) != 4 || got[2] != "db.service" || got[3] != "web.service" {
					t.Fatalf("new invocation did not use new policy: %v", got)
				}
			}
		})
	}
}

// stopCommandLauncher ends a workload when its stop command runs, and can
// refuse the stop command of one unit.
type stopCommandLauncher struct {
	fakeLauncher
	refuse string
	guard  sync.Mutex
	work   map[string]*fakeProc
}

func (l *stopCommandLauncher) Start(ctx context.Context, spec runtime.StartSpec) (runtime.Process, error) {
	if len(spec.Argv) == 2 && spec.Argv[1] == l.refuse {
		return nil, errors.New("injected stop command failure")
	}
	p, err := l.fakeLauncher.Start(ctx, spec)
	if err != nil {
		return nil, err
	}
	l.guard.Lock()
	defer l.guard.Unlock()
	if len(spec.Argv) == 2 {
		l.work[spec.Argv[1]+".service"].die(0)
	} else {
		if l.work == nil {
			l.work = make(map[string]*fakeProc)
		}
		l.work[spec.Unit] = p.(*fakeProc)
	}
	return p, nil
}

// stopCommands lists the units whose stop command ran, in order.
func (l *stopCommandLauncher) stopCommands() []string {
	var names []string
	for _, spec := range l.specs() {
		if len(spec.Argv) == 2 {
			names = append(names, spec.Argv[1])
		}
	}
	return names
}

func stoppableUnit(name, directives string) string {
	return "[Unit]\n" + directives + "[Service]\nExecStart=C:\\Tools\\work.exe\nExecStop=C:\\Tools\\stop.exe " + name + "\n"
}

func configurationWarnings(t *testing.T, m *Manager) []string {
	t.Helper()
	st, err := m.Status("")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range st.Machine.DaemonEvents {
		if ev.Code == journal.DaemonEventConfigurationWarning {
			out = append(out, ev.Unit+" "+ev.Reason)
		}
	}
	return out
}

// Reversing After= between two units while one keeps running leaves the old
// and the new order in one stop plan.
func TestReversedOrderKeepsStopsOrderly(t *testing.T) {
	for _, tc := range []struct {
		name, action, refuse string
		idle                 bool
		stopped              []string
	}{
		{name: "shutdown", action: "shutdown", stopped: []string{"a", "b", "other", "outer", "peer"}},
		{name: "shutdown with b idle", action: "shutdown", idle: true, stopped: []string{"a", "other", "outer", "peer"}},
		{name: "shutdown with a failure", action: "shutdown", refuse: "other", stopped: []string{"a", "b", "outer", "peer"}},
		{name: "stop", action: "stop", stopped: []string{"a", "b", "outer", "peer"}},
		{name: "bound peer exits", action: "exit", stopped: []string{"a", "b", "outer", "peer"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launch := &stopCommandLauncher{refuse: tc.refuse}
			const bound = "BindsTo=peer.service\n"
			m := managerWith(t, launch, map[string]string{
				"peer.service":  stoppableUnit("peer", ""),
				"a.service":     stoppableUnit("a", bound+"After=b.service\n"),
				"b.service":     stoppableUnit("b", bound),
				"outer.service": stoppableUnit("outer", bound+"After=a.service\n"),
				"other.service": stoppableUnit("other", ""),
			})
			start := []string{"b", "a", "outer", "other"}
			if tc.idle {
				start = start[1:]
			}
			for _, name := range start {
				if _, err := m.Start(context.Background(), name); err != nil {
					t.Fatal(err)
				}
			}
			writeUnit(t, m.cfg.UnitsDir(), "a.service", stoppableUnit("a", bound))
			writeUnit(t, m.cfg.UnitsDir(), "b.service", stoppableUnit("b", bound+"After=a.service\n"))
			if res, err := m.Reload(); err != nil || len(res.Errors) != 0 || res.Cycle != "" {
				t.Fatalf("reload: %+v, %v", res, err)
			}
			if !tc.idle {
				if _, err := m.Restart(context.Background(), "b"); err != nil {
					t.Fatal(err)
				}
			}
			earlier := len(launch.stopCommands())

			var err error
			switch tc.action {
			case "shutdown":
				err = m.Shutdown(context.Background())
			case "stop":
				_, err = m.Stop("peer")
			case "exit":
				m.mu.Lock()
				peer := m.units["peer.service"].proc.(*fakeProc)
				m.mu.Unlock()
				peer.die(1)
				waitCond(t, func() bool {
					m.mu.Lock()
					defer m.mu.Unlock()
					// The peer's own stop command also runs after its exit.
					return m.units["a.service"].state == core.Inactive && m.boundStopsDone == nil && len(launch.stopCommands()) == earlier+4
				})
			}
			if tc.refuse == "" && err != nil {
				t.Fatal(err)
			}
			if tc.refuse != "" && (err == nil || !strings.Contains(err.Error(), tc.refuse+".service: ")) {
				t.Fatalf("real failure was lost: %v", err)
			}

			got := launch.stopCommands()[earlier:]
			if outer, a := slices.Index(got, "outer"), slices.Index(got, "a"); outer > a {
				t.Errorf("unrelated ordering was lost: %v", got)
			}
			if i := slices.Index(got, "peer"); i >= 0 && tc.action == "stop" && i != len(got)-1 {
				t.Errorf("peer stopped before its dependents: %v", got)
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.stopped) {
				t.Errorf("stop commands ran for %v, want %v", got, tc.stopped)
			}
			want := []string{"b.service stop order conflict with a.service (After/Before), waits ignored in this stop: 1"}
			if warnings := configurationWarnings(t, m); !slices.Equal(warnings, want) {
				t.Errorf("warnings = %q, want %q", warnings, want)
			}
		})
	}
}

func TestTargetOrderedAfterItsMemberStopsAndRestarts(t *testing.T) {
	launch := &stopCommandLauncher{}
	m := managerWith(t, launch, map[string]string{
		"app.target":     "[Unit]\nWants=worker.service\nAfter=worker.service\n",
		"worker.service": stoppableUnit("worker", "PartOf=app.target\n"),
	})
	if _, err := m.Start(context.Background(), "app.target"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Restart(context.Background(), "app.target"); err != nil {
		t.Fatal(err)
	}
	assertState(t, m, "worker.service", core.Active)
	if _, err := m.Stop("app.target"); err != nil {
		t.Fatal(err)
	}
	assertState(t, m, "worker.service", core.Inactive)
	if got := launch.stopCommands(); !slices.Equal(got, []string{"worker", "worker"}) {
		t.Fatalf("stop commands ran for %v", got)
	}
	if got := configurationWarnings(t, m); len(got) != 2 {
		t.Fatalf("want one warning for the restart and one for the stop, got %q", got)
	}
}

func TestConfigWarningReasonIsNeverDropped(t *testing.T) {
	unit := strings.Repeat("u", 100) + ".service"
	for _, text := range []string{"", "bad value 02:00:00", "Environment=TOKEN=1", strings.Repeat("é", 200)} {
		reason := configWarningReason(unit, text, "configuration error")
		if _, ok := journal.PublicDetail(unit + " " + reason); !ok {
			t.Errorf("%q gave the unusable reason %q", text, reason)
		}
	}
	if got := configWarningReason("a.service", "requires missing db.service", "configuration error"); got != "requires missing db.service" {
		t.Errorf("reason = %q", got)
	}
}
