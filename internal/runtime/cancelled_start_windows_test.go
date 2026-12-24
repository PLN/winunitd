//go:build windows

package runtime

import (
	"context"
	"errors"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// A cancelled start creates nothing, and a start cancelled while Windows works
// on it stops at the next step: the program itself never runs.
func TestCancelledStartNeverRunsTheProgram(t *testing.T) {
	spec := StartSpec{Argv: []string{testAbs(t), winunitdHelperArgPrefix + "sleep"}, Env: helperEnv("WINUNITD_JOB_HELPER=sleep")}

	t.Run("before", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		created := false
		spec := spec
		spec.Assigned = func(int, Job) { created = true }
		p, err := (&winLauncher{}).Start(ctx, spec)
		if p != nil || !errors.Is(err, context.Canceled) || created {
			t.Fatalf("start with an ended context: process=%v created=%v error=%v", p != nil, created, err)
		}
	})

	t.Run("while the account session opens", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		setup := processSetup{openAccount: func(AccountSessionSpec) (*AccountSession, error) {
			cancel()
			return &AccountSession{Logon: LogonS4U}, nil
		}}
		openJob := func(JobLimits) (*UnitJob, error) {
			t.Error("the launch went on after its cancellation")
			return nil, errors.New("unexpected job")
		}
		spec := spec
		spec.User = `.\alice`
		p, err := (&winLauncher{}).createWithSetup(ctx, spec, openJob, makeStdPipe, openNUL, setup)
		if p == nil || p.account == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled launch lost its account session: %v", err)
		}
		if owner, cleanup := failedProcessStart(p, err); owner != nil {
			t.Fatal(cleanup)
		}
	})

	t.Run("while the process is created", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		resumed := false
		setup := processSetup{resume: func(h windows.Handle) (uint32, error) {
			resumed = true
			return windows.ResumeThread(h)
		}}
		spec := spec
		spec.Assigned = func(int, Job) { cancel() }
		p, err := (&winLauncher{}).createWithSetup(ctx, spec, OpenUnitJobWith, makeStdPipe, openNUL, setup)
		if p == nil {
			t.Fatalf("cancelled launch lost its process: %v", err)
		}
		if stopErr := p.Stop(2 * time.Second); stopErr != nil {
			t.Fatal(stopErr)
		}
		if resumed || !errors.Is(err, context.Canceled) {
			t.Fatalf("resumed=%v error=%v", resumed, err)
		}
	})
}
