//go:build windows

package runtime

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/helper"
	"golang.org/x/sys/windows"
)

func TestPostCreationSetupFailuresRetainNativeOwnership(t *testing.T) {
	for _, stage := range []string{"outer-job", "unit-job", "io-priority", "resume-thread", "close-thread"} {
		for _, retain := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/retain=%v", stage, retain), func(t *testing.T) {
				outer, err := OpenDaemonJob()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := outer.Close(); err != nil {
						t.Errorf("outer job cleanup: %v", err)
					}
				})
				injected := errors.New("injected " + stage + " failure")
				var setup processSetup
				called := false
				switch stage {
				case "outer-job":
					setup.assignDaemon = func(*DaemonJob, windows.Handle) error { called = true; return injected }
				case "unit-job":
					setup.assignUnit = func(*UnitJob, windows.Handle) error { called = true; return injected }
				case "io-priority":
					setup.priority = func(windows.Handle, uint32) error { called = true; return injected }
				case "resume-thread":
					setup.resume = func(windows.Handle) (uint32, error) { called = true; return 0, injected }
				case "close-thread":
					setup.closeThread = func(h windows.Handle) error {
						called = true
						if retain {
							if err := windows.SetHandleInformation(h, protectHandleFromClose, protectHandleFromClose); err != nil {
								return err
							}
							// A real native CloseHandle rejection after ResumeThread.
							return windows.CloseHandle(h)
						}
						return injected
					}
				}
				spec := StartSpec{Argv: []string{testAbs(t), winunitdHelperArgPrefix + "sleep"}, Env: helperEnv("WINUNITD_JOB_HELPER=sleep"), Limits: JobLimits{IoPrioritySet: true, IoPriority: 2}}
				p, cause := (&winLauncher{daemon: outer}).createWithSetup(context.Background(), spec, OpenUnitJobWith, makeStdPipe, openNUL, setup)
				if p == nil {
					t.Fatal("post-creation failure lost resource owner")
				}
				t.Cleanup(func() {
					for _, h := range []windows.Handle{p.thread, p.process} {
						if h != 0 {
							_ = windows.SetHandleInformation(h, protectHandleFromClose, 0)
						}
					}
					if err := p.Stop(2 * time.Second); err != nil {
						t.Errorf("fixture cleanup: %v", err)
					}
				})
				if !called || cause == nil || p.PID() == 0 || p.unassigned != (stage == "outer-job" || stage == "unit-job") {
					t.Fatalf("wrong setup boundary: called=%v error=%v pid=%d unassigned=%v", called, cause, p.PID(), p.unassigned)
				}
				probe, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(p.PID()))
				if err != nil {
					t.Fatal(err)
				}
				defer windows.CloseHandle(probe)
				if retain {
					if err := windows.SetHandleInformation(p.process, protectHandleFromClose, protectHandleFromClose); err != nil {
						t.Fatal(err)
					}
				}
				owner, err := failedProcessStart(p, cause)
				if !errors.Is(err, cause) || (owner != nil) != retain || (retain && owner != p) {
					t.Fatalf("failure/cleanup ownership lost: owner=%v error=%v", owner != nil, err)
				}
				if state, err := windows.WaitForSingleObject(probe, 0); err != nil || state != windows.WAIT_OBJECT_0 {
					t.Fatalf("created process survived failed launch: state=%d error=%v", state, err)
				}
				if retain {
					if p.closed || p.process == 0 {
						t.Fatal("unfinished native close was reported released")
					}
					for _, h := range []windows.Handle{p.thread, p.process} {
						if h != 0 {
							if err := windows.SetHandleInformation(h, protectHandleFromClose, 0); err != nil {
								t.Fatal(err)
							}
						}
					}
					if err := owner.Stop(time.Second); err != nil {
						t.Fatal("native close retry", err)
					}
				}
				if !p.closed || p.process != 0 || p.thread != 0 || p.stdout != nil || p.stderr != nil || p.job.handle != 0 || p.launchHandles != [5]windows.Handle{} {
					t.Fatal("confirmed cleanup retained native resources")
				}
			})
		}
	}
}

// A launch step that fails after a session logon opened is an AccountError when
// the selected session has signed out, and stays the plain launch error while
// the session is still signed in.
func TestSessionLogonLaunchFailureAfterSignOutIsAccountError(t *testing.T) {
	const sid, session = "S-1-5-21-1-2-3-1001", 7
	for _, signedIn := range []bool{false, true} {
		t.Run(fmt.Sprintf("signedIn=%v", signedIn), func(t *testing.T) {
			injected := errors.New("injected job failure")
			var asked []uint32
			setup := processSetup{
				openAccount: func(AccountSessionSpec) (*AccountSession, error) {
					return &AccountSession{Info: UserInfo{SID: sid}, Logon: LogonSession, SessionID: session}, nil
				},
				signedIn: func(id uint32, got string) bool {
					if got != sid {
						t.Errorf("signed-in check for %s, want %s", got, sid)
					}
					asked = append(asked, id)
					return signedIn
				},
			}
			openJob := func(JobLimits) (*UnitJob, error) { return nil, injected }
			spec := StartSpec{Argv: []string{testAbs(t)}, User: `.\alice`, UserSession: true}
			p, err := (&winLauncher{}).createWithSetup(context.Background(), spec, openJob, makeStdPipe, openNUL, setup)
			if owner, cleanup := failedProcessStart(p, err); owner != nil || !errors.Is(cleanup, err) {
				t.Fatalf("failed launch cleanup: owner=%v error=%v", owner != nil, cleanup)
			}
			if !errors.Is(err, injected) || len(asked) != 1 || asked[0] != session {
				t.Fatalf("error = %v, signed-in checks = %v", err, asked)
			}
			var account *AccountError
			if got := errors.As(err, &account); got == signedIn {
				t.Fatalf("AccountError = %v with signedIn=%v: %v", got, signedIn, err)
			}
			if !signedIn && !strings.Contains(err.Error(), "session 7: signed out during the launch") {
				t.Fatalf("error lacks the sign-out reason: %v", err)
			}
		})
	}
}

// Without the helper program beside the executable a User= unit cannot start.
// That is an account failure naming the file, before anything logs on.
func TestMissingHelperIsAnAccountError(t *testing.T) {
	standIn := findHelper
	findHelper = installedHelper
	t.Cleanup(func() { findHelper = standIn })
	setup := processSetup{openAccount: func(AccountSessionSpec) (*AccountSession, error) {
		t.Error("logged on without a helper program")
		return nil, errors.New("unexpected logon")
	}}
	spec := StartSpec{Argv: []string{testAbs(t)}, User: `.\alice`}
	_, err := (&winLauncher{}).createWithSetup(context.Background(), spec, OpenUnitJobWith, makeStdPipe, openNUL, setup)
	var account *AccountError
	want := filepath.Join(filepath.Dir(testAbs(t)), helper.Program)
	if !errors.As(err, &account) || !strings.Contains(err.Error(), want) {
		t.Fatalf("start without %s: %v", want, err)
	}
}

type fakeKeeper struct{ ended bool }

func (k *fakeKeeper) PID() int                   { return 1 }
func (k *fakeKeeper) SID() string                { return "" }
func (k *fakeKeeper) Alive() bool                { return !k.ended }
func (k *fakeKeeper) Kill() error                { k.ended = true; return nil }
func (k *fakeKeeper) Wait(context.Context) error { return nil }

// A launch on another process's logon joins that process's account session: no
// logon and no profile keeper of its own. The session outlasts whichever of
// the two closes first. When its keeper has ended there is nothing to join; an
// S4U launch then logs on again.
func TestLaunchSharesAnotherProcessAccountSession(t *testing.T) {
	injected := errors.New("injected job failure")
	openJob := func(JobLimits) (*UnitJob, error) { return nil, injected }
	for _, helperFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("helperFirst=%v", helperFirst), func(t *testing.T) {
			keeper := &fakeKeeper{}
			session := &AccountSession{Logon: LogonS4U, plat: accountPlatform{keeper: keeper}}
			main := &winProc{account: session, logon: LogonS4U}
			opened := 0
			setup := processSetup{openAccount: func(spec AccountSessionSpec) (*AccountSession, error) {
				opened++
				if spec.From != nil || spec.Session {
					t.Errorf("logon after the keeper ended: %+v, want plain S4U", spec)
				}
				return &AccountSession{Logon: LogonS4U}, nil
			}}
			spec := StartSpec{Argv: []string{testAbs(t)}, User: `.\alice`, UserLogonOf: main}
			helper, err := (&winLauncher{}).createWithSetup(context.Background(), spec, openJob, makeStdPipe, openNUL, setup)
			if !errors.Is(err, injected) || opened != 0 || helper.account != session || helper.logon != LogonS4U {
				t.Fatalf("launch opened %d sessions, error %v; want the invocation's session", opened, err)
			}
			first, last := helper, main
			if !helperFirst {
				first, last = main, helper
			}
			if err := first.Close(); err != nil || keeper.ended {
				t.Fatalf("first close: %v, keeper ended %v", err, keeper.ended)
			}
			if err := last.Close(); err != nil || !keeper.ended {
				t.Fatalf("last close: %v, keeper ended %v", err, keeper.ended)
			}

			main.account = &AccountSession{Logon: LogonS4U, plat: accountPlatform{keeper: keeper}}
			if _, err := (&winLauncher{}).createWithSetup(context.Background(), spec, openJob, makeStdPipe, openNUL, setup); !errors.Is(err, injected) || opened != 1 {
				t.Fatalf("launch after the keeper ended: %d logons, %v", opened, err)
			}
		})
	}
}

// A launch on the session logon of a process whose account session cannot be
// shared any more opens its own from that process's, without selecting a session, and its cleanup leaves the other
// account session open. Once the other process is closed there is nothing to
// copy, and the launch fails before opening anything.
func TestLaunchOnAnotherProcessLogon(t *testing.T) {
	const sid = "S-1-5-21-1-2-3-1001"
	from := &AccountSession{Info: UserInfo{SID: sid}, Logon: LogonSession, SessionID: 7}
	main := &winProc{account: from}
	var opened []AccountSessionSpec
	setup := processSetup{
		openAccount: func(spec AccountSessionSpec) (*AccountSession, error) {
			opened = append(opened, spec)
			return &AccountSession{Info: UserInfo{SID: sid}, Logon: LogonSession, SessionID: 7}, nil
		},
		signedIn: func(uint32, string) bool {
			t.Error("a launch on another process's logon asked for its session")
			return false
		},
	}
	injected := errors.New("injected job failure")
	openJob := func(JobLimits) (*UnitJob, error) { return nil, injected }
	spec := StartSpec{Argv: []string{testAbs(t)}, User: `.\alice`, UserLogonOf: main}
	p, err := (&winLauncher{}).createWithSetup(context.Background(), spec, openJob, makeStdPipe, openNUL, setup)
	if owner, cleanup := failedProcessStart(p, err); owner != nil || !errors.Is(cleanup, err) {
		t.Fatalf("failed launch cleanup: owner=%v error=%v", owner != nil, cleanup)
	}
	var account *AccountError
	if !errors.Is(err, injected) || errors.As(err, &account) {
		t.Fatalf("error = %v, want the plain launch error", err)
	}
	if len(opened) != 1 || opened[0].From != from || opened[0].Session {
		t.Fatalf("account session opened with %+v, want From the invocation's", opened)
	}
	if p.account != nil || from.plat.closed || main.accountSession() != from {
		t.Fatal("the launch's cleanup closed the other process's account session")
	}

	_, err = (&winLauncher{}).createWithSetup(context.Background(), StartSpec{Argv: []string{testAbs(t)}, User: `.\alice`, UserLogonOf: &winProc{}}, openJob, makeStdPipe, openNUL, setup)
	if !errors.As(err, &account) || len(opened) != 1 {
		t.Fatalf("launch on a closed process's logon: %v after %d opens", err, len(opened))
	}
}
