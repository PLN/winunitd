package manager

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
)

var errNoController = errors.New("no domain controller is available")

// testBorrowHost is a host whose account lingers but cannot log on by itself.
// logons counts its own tries; every manager it starts is in procs, in order.
func testBorrowHost(t *testing.T) (h *UserHost, logons *atomic.Int32, procs *[]*stoppableUserMgr) {
	h = testLevelHost(t)
	mustLinger(t, h, testSIDA, true)
	logons = new(atomic.Int32)
	h.cfg.LingerToken = func(runtime.LingerRecord) (*runtime.UserToken, error) {
		logons.Add(1)
		return nil, errNoController
	}
	h.cfg.BorrowToken = func(sid string) (*runtime.UserToken, error) {
		return &runtime.UserToken{Info: runtime.UserInfo{SID: sid}, SessionID: 1, Source: runtime.LingerTokenPathSession}, nil
	}
	procs = new([]*stoppableUserMgr)
	h.cfg.Start = func(spec runtime.UserManagerSpec) (runtime.UserManagerProc, error) {
		p := newStoppable(spec.SID, false)
		*procs = append(*procs, p)
		return p, nil
	}
	return h, logons, procs
}

func TestBackgroundBorrowsASignInUntilItEnds(t *testing.T) {
	h, logons, procs := testBorrowHost(t)
	h.StartLingering()
	if len(*procs) != 0 {
		t.Fatal("started without any logon")
	}
	if r := h.RecoveryStatus(); len(r) != 1 || r[0].Error != errNoController.Error() {
		t.Fatalf("status %+v", r)
	}
	// The sign-in does not wait for the delay of the failed logon.
	h.Logon(1)
	if len(*procs) != 1 || logons.Load() != 2 {
		t.Fatalf("%d managers after %d logons", len(*procs), logons.Load())
	}
	if s := h.decisionSnapshot().instances; len(s) != 1 || s[0].Mode != userModeHeadlessSession || s[0].SessionID != 1 {
		t.Fatalf("instances %+v", s)
	}
	// Its sign-out ends exactly this manager, in order, though linger continues.
	h.Logoff(1)
	first := (*procs)[0]
	if first.asked.Load() != 1 || first.aliveAtKill.Load() || h.ManagerCount() != 0 || !h.Lingering(testSIDA) {
		t.Fatalf("asked %d, terminated alive %v, %d instances", first.asked.Load(), first.aliveAtKill.Load(), h.ManagerCount())
	}
	// Then a logon of its own is tried again, and one replacement follows.
	h.cfg.LingerToken = func(rec runtime.LingerRecord) (*runtime.UserToken, error) {
		return &runtime.UserToken{Info: runtime.UserInfo{SID: rec.SID}, Source: runtime.LingerTokenPathS4U}, nil
	}
	h.StartLingering()
	h.StartLingering()
	if len(*procs) != 2 || h.decisionSnapshot().instances[0].Mode != userModeHeadlessS4U {
		t.Fatalf("%d managers", len(*procs))
	}
	h.Logon(1)
	h.Logoff(1)
	if (*procs)[1].asked.Load() != 0 {
		t.Fatal("a sign-out stopped a manager with a logon of its own")
	}
}

// Another sign-in of the account does not carry the borrowed one on.
func TestBorrowedSignInIsNotReplacedByAnother(t *testing.T) {
	h, _, procs := testBorrowHost(t)
	token := h.cfg.QueryToken
	h.cfg.QueryToken = func(uint32) (*runtime.UserToken, error) { return token(1) }
	h.Logon(1)
	h.Logon(3)
	h.StartLingering()
	if len(*procs) != 1 {
		t.Fatalf("%d managers", len(*procs))
	}
	h.Logoff(1)
	h.Logon(1)
	if (*procs)[0].asked.Load() != 1 {
		t.Fatal("the manager outlived the sign-in it borrowed")
	}
}

func TestSignOutDuringABorrowedLaunchStopsAtAdoption(t *testing.T) {
	for _, during := range []string{"token", "launch"} {
		t.Run(during, func(t *testing.T) {
			h, _, procs := testBorrowHost(t)
			again := func(at string) {
				if at == during { // signed out and in again: another sign-in
					h.recordLogoff(1)
					h.dispatchLogon(1, false)
				}
			}
			borrow, launch := h.cfg.BorrowToken, h.cfg.Start
			h.cfg.BorrowToken = func(sid string) (*runtime.UserToken, error) { again("token"); return borrow(sid) }
			h.cfg.Start = func(spec runtime.UserManagerSpec) (runtime.UserManagerProc, error) {
				again("launch")
				return launch(spec)
			}
			h.Logon(1)
			h.StartLingering()
			for _, p := range *procs {
				if p.Alive() {
					t.Fatal("a manager runs on a sign-in that ended")
				}
			}
			if h.alive(backgroundKey(testSIDA)) {
				t.Fatal("instance kept")
			}
		})
	}
}

// A sign-in helps a manager that waits for a logon, once; the delay goes on
// growing. It does not help one that crashes.
func TestSignInWakesAWaitingBackgroundOnce(t *testing.T) {
	h, logons, procs := testBorrowHost(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h.cfg.Now = func() time.Time { return now }
	h.cfg.BorrowToken = func(string) (*runtime.UserToken, error) { return nil, errors.New("access is denied") }
	h.StartLingering()
	h.Logon(1)
	h.Logon(1) // the same sign-in
	if logons.Load() != 2 {
		t.Fatalf("%d logons", logons.Load())
	}
	if delay := userRestartDelay(h, testSIDA); delay != 2*userRecoveryMinDelay {
		t.Fatalf("delay %v", delay)
	}
	if r := h.RecoveryStatus(); !strings.Contains(r[0].Error, errNoController.Error()) || !strings.Contains(r[0].Error, "access is denied") {
		t.Fatalf("status %+v", r)
	}
	h.cfg.BorrowToken = func(sid string) (*runtime.UserToken, error) {
		return &runtime.UserToken{Info: runtime.UserInfo{SID: sid}, SessionID: 1, Source: runtime.LingerTokenPathSession}, nil
	}
	now = now.Add(time.Minute)
	h.StartLingering()
	(*procs)[0].end()
	h.cfg.Sessions = func() ([]uint32, error) { return []uint32{1}, nil }
	h.Reconcile() // sees the exit
	token := h.cfg.QueryToken
	h.cfg.QueryToken = func(uint32) (*runtime.UserToken, error) { return token(1) }
	h.Logon(3)
	if r := h.RecoveryStatus(); len(*procs) != 1 || len(r) != 1 || r[0].State != "waiting" {
		t.Fatalf("a sign-in ended the delay after a crash: %+v", r)
	}
}

// A process that has ended can leave others of its job behind.
func TestNoLogonWhileThePreviousManagerIsCleanedUp(t *testing.T) {
	h, logons, _ := testBorrowHost(t)
	p := &failingUserMgr{fakeUserMgr: fakeUserMgr{sid: testSIDA}}
	p.alive.Store(true)
	p.fail.Store(true)
	defer p.fail.Store(false)
	h.cfg.Start = func(runtime.UserManagerSpec) (runtime.UserManagerProc, error) { return p, nil }
	h.Logon(1)
	h.StartLingering()
	h.Logoff(1)
	p.alive.Store(false)
	before := logons.Load()
	h.StartLingering()
	if state := levelState(h, testSIDA, protocol.LevelBackground).State; state != protocol.LevelStateStopping || logons.Load() != before {
		t.Fatalf("%s, %d more logons", state, logons.Load()-before)
	}
	p.fail.Store(false)
	h.Reconcile()
	h.StartLingering()
	if logons.Load() != before+1 {
		t.Fatalf("%d logons after the cleanup", logons.Load()-before)
	}
}
