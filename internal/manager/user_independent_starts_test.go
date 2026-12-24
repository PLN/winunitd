package manager

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/runtime"
)

// A manager that exited is not shown as running while its next logon fails, and
// that logon is delayed like any other failed start.
func TestExitedManagerWaitsWhileItsLogonFails(t *testing.T) {
	h, _ := testLingerHost(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h.cfg.Now = func() time.Time { return now }
	if _, err := h.EnableLinger(testSIDA); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	p := h.bySID[testSIDA].proc.(*fakeUserMgr)
	h.mu.Unlock()
	var logons atomic.Int32
	h.cfg.LingerToken = func(runtime.LingerRecord) (*runtime.UserToken, error) {
		logons.Add(1)
		return nil, errors.New("no domain controller is available")
	}
	p.alive.Store(false)
	now = now.Add(userRecoveryStableTime)
	for range 3 {
		h.StartLingering()
	}
	r := h.RecoveryStatus()
	if len(r) != 1 || r[0].State != "waiting" || r[0].Error != "no domain controller is available" || r[0].NextAttemptAt != now.Add(2*userRecoveryMinDelay).Format(time.RFC3339Nano) {
		t.Fatalf("status %+v", r)
	}
	if logons.Load() != 1 || p.kills.Load() != 1 {
		t.Fatalf("logons=%d, releases=%d", logons.Load(), p.kills.Load())
	}
}

// The session lookup that follows an exit can fail too, before its user is known.
func TestPassReleasesAnExitedManagerBeforeTheLookup(t *testing.T) {
	h, _, procs := testUserHost(t, map[uint32]string{1: testSIDA}, nil)
	h.cfg.Sessions = func() ([]uint32, error) { return []uint32{1}, nil }
	h.Logon(1)
	procs[testSIDA].alive.Store(false)
	h.cfg.QueryToken = func(uint32) (*runtime.UserToken, error) { return nil, errors.New("access is denied") }
	h.Reconcile()
	s := h.decisionSnapshot()
	if len(s.instances) != 1 || s.instances[0].State != "waiting" || s.instances[0].PID != 0 || procs[testSIDA].kills.Load() != 1 {
		t.Fatalf("instances %+v", s.instances)
	}
}

// One lookup, logon or start that hangs holds up nobody else, and later passes
// neither wait for it nor ask for that user again.
func TestHangingUserHoldsUpNobodyElse(t *testing.T) {
	const others = maxNativeUserWork + 1 // more than there are places
	for _, hang := range []string{"session lookup", "session start", "linger logon", "linger start"} {
		t.Run(hang, func(t *testing.T) {
			h, store := testLingerHost(t)
			release, entered := make(chan struct{}), make(chan struct{})
			var once sync.Once
			var hung atomic.Int32
			block := func(sid, at string) {
				if sid == testSIDA && at == hang {
					hung.Add(1)
					once.Do(func() { close(entered) })
					<-release
				}
			}
			session := hang == "session lookup" || hang == "session start"
			kind := "linger start"
			if session {
				kind = "session start"
			}
			h.cfg.Sessions = func() ([]uint32, error) {
				if session {
					return []uint32{1}, nil
				}
				return nil, nil
			}
			query, logon, launch := h.cfg.QueryToken, h.cfg.LingerToken, h.cfg.Start
			h.cfg.QueryToken = func(id uint32) (*runtime.UserToken, error) { block(testSIDA, "session lookup"); return query(id) }
			h.cfg.LingerToken = func(r runtime.LingerRecord) (*runtime.UserToken, error) {
				block(r.SID, "linger logon")
				return logon(r)
			}
			h.cfg.Start = func(s runtime.UserManagerSpec) (runtime.UserManagerProc, error) {
				block(s.SID, kind)
				return launch(s)
			}
			if !session {
				if err := store.Put(runtime.LingerRecord{SID: testSIDA}); err != nil {
					t.Fatal(err)
				}
			}
			h.scheduleReconcile()
			awaitNativeWork(t, entered)
			var sids []string
			for i := range others {
				sid := fmt.Sprintf("S-1-5-21-1-2-3-%d", 5000+i)
				sids = append(sids, sid)
				if err := store.Put(runtime.LingerRecord{SID: sid}); err != nil {
					t.Fatal(err)
				}
			}
			// One later pass starts all of them, although there are more than places.
			waitCond(t, func() bool { return h.NativeWorkCount() == 1 })
			var pass atomic.Bool
			go func() { h.Reconcile(); h.StartLingering(); pass.Store(true) }()
			waitCond(t, pass.Load) // a hanging lookup delays it by sessionUserWait
			for _, sid := range sids {
				if !h.Alive(sid) {
					t.Errorf("%s did not start", sid)
				}
			}
			if hung.Load() != 1 {
				t.Errorf("asked %d times for the user that hangs", hung.Load())
			}
			close(release)
			waitCond(t, func() bool { return h.Alive(testSIDA) && h.NativeWorkCount() == 0 })
		})
	}
}
