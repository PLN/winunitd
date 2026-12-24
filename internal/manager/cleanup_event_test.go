package manager

import (
	"context"
	"errors"
	"testing"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/unit"
)

func TestStaleCleanupEventCannotChangeReplacement(t *testing.T) {
	for _, source := range []string{"watchdog", "exit", "launch", "ended-launch", "activation"} {
		for _, failed := range []bool{false, true} {
			label := source + "/success"
			if failed {
				label = source + "/failure"
			}
			t.Run(label, func(t *testing.T) {
				const name = "work.service"
				m := managerWith(t, &fakeLauncher{}, map[string]string{name: "[Service]\nExecStart=C:\\Tools\\work.exe\n"})
				if _, err := m.Start(context.Background(), name); err != nil {
					t.Fatal(err)
				}
				m.mu.Lock()
				rt := m.units[name]
				owner, proc := runtimeIdentity{name: name, record: rt, gen: rt.gen}, rt.proc
				capturedUnit := rt.ownedUnit()
				m.mu.Unlock()
				// Capture the accepted cleanup instruction, then model a delayed
				// result arriving after explicit stop has already resolved it.
				var deliver func(error) bool
				if source == "watchdog" {
					effect := m.acceptWatchdogFailure(owner)
					if effect == nil {
						t.Fatal("watchdog cleanup was not accepted")
					}
					deliver = func(err error) bool { return m.applyWatchdogCleanup(watchdogCleanup{effect: effect, err: err}) }
				} else if source == "exit" {
					effect := m.acceptProcessExitCleanup(name, proc)
					if effect == nil {
						t.Fatal("exit cleanup was not accepted")
					}
					always := &unit.ServiceSpec{Restart: unit.RestartAlways}
					deliver = func(err error) bool {
						return m.applyProcessExit(processExitCompletion{owner: effect.owner, process: proc, cleanupErr: err, service: always}) != nil
					}
				} else {
					effect := &launchEffect{owner: owner, unit: capturedUnit, operation: context.Background(), ctx: context.Background()}
					result := launchResult{process: proc}
					deliver = func(err error) bool {
						if source != "activation" {
							result = reportLaunch(errors.New("old start failed"), launchFault{"start cleanup", err}).retryable()
							result.process, result.ended = proc, source == "ended-launch"
						}
						m.mu.Lock()
						defer m.mu.Unlock()
						decision := m.finishLaunchLocked(effect, result)
						return decision.err == nil || decision.abandon || decision.recovery != nil
					}
				}
				if _, err := m.Stop(name); err != nil {
					t.Fatal(err)
				}
				if _, err := m.Start(context.Background(), name); err != nil {
					t.Fatal(err)
				}
				m.mu.Lock()
				replacement := rt.proc
				m.mu.Unlock()
				var lateErr error
				if failed {
					lateErr = errors.New("old cleanup failed")
				}
				if deliver(lateErr) {
					t.Fatal("stale cleanup authorized recovery")
				}
				m.mu.Lock()
				unchanged := rt.proc == replacement && rt.state == core.Active && rt.err == "" && !rt.cleanupPending()
				m.mu.Unlock()
				if !unchanged || !replacement.Alive() {
					t.Fatal("stale cleanup changed replacement ownership or diagnostics")
				}
			})
		}
	}
}
