package manager

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/PLN/winunitd/internal/runtime"
)

// What happens while Windows creates the manager ends that start only when the
// account lost the sign-in, the grant or the admission it was accepted for.
func TestStartInFlightEndsOnlyWhenNoLongerWanted(t *testing.T) {
	explicit := func(rules map[string]string) UserAdmission { return UserAdmission{Mode: "explicit", Users: rules} }
	for _, tc := range []struct {
		name   string
		linger bool
		during func(t *testing.T, h *UserHost)
		kept   bool
	}{
		{name: "second sign-in event", kept: true, during: func(_ *testing.T, h *UserHost) { h.Logon(1) }},
		{name: "periodic pass", kept: true, during: func(_ *testing.T, h *UserHost) { h.Reconcile() }},
		{name: "policy edit for another user", kept: true, during: func(t *testing.T, h *UserHost) {
			mustAdmit(t, h, explicit(map[string]string{testSIDA: "enabled", testSIDB: "disabled"}))
		}},
		{name: "sign-out with another session left", during: func(_ *testing.T, h *UserHost) { h.Logon(3); h.recordLogoff(1) }},
		{name: "sign-out", during: func(_ *testing.T, h *UserHost) { h.recordLogoff(1) }},
		{name: "sign-out and sign-in again", during: func(_ *testing.T, h *UserHost) { h.recordLogoff(1); h.Logon(1) }},
		{name: "denying policy", during: func(t *testing.T, h *UserHost) {
			if _, err := h.acceptAdmissionPolicy(explicit(map[string]string{testSIDA: "disabled"})); err != nil {
				t.Error(err)
			}
		}},
		{name: "policy that denies and allows again", during: func(t *testing.T, h *UserHost) {
			for _, rule := range []string{"disabled", "enabled"} {
				if _, err := h.acceptAdmissionPolicy(explicit(map[string]string{testSIDA: rule})); err != nil {
					t.Error(err)
				}
			}
		}},
		{name: "policy that now asks for unit files", during: func(t *testing.T, h *UserHost) { mustAdmit(t, h, UserAdmission{Mode: "unit-files"}) }},
		{name: "grant of a signed-in user removed", kept: true, during: func(t *testing.T, h *UserHost) {
			mustLinger(t, h, testSIDA, true)
			mustLinger(t, h, testSIDA, false)
		}},
		{name: "session moved to the grant, which is then removed", during: func(t *testing.T, h *UserHost) {
			mustLinger(t, h, testSIDA, true)
			h.recordLogoff(1)
			mustLinger(t, h, testSIDA, false)
			h.Logon(1)
		}},
		{name: "linger change of another user", linger: true, kept: true, during: func(t *testing.T, h *UserHost) { mustLinger(t, h, testSIDB, true) }},
		{name: "same grant again", linger: true, kept: true, during: func(t *testing.T, h *UserHost) { mustLinger(t, h, testSIDA, true) }},
		{name: "grant removed", linger: true, during: func(t *testing.T, h *UserHost) { mustLinger(t, h, testSIDA, false) }},
		{name: "grant replaced by the same", linger: true, during: func(t *testing.T, h *UserHost) {
			mustLinger(t, h, testSIDA, false)
			mustLinger(t, h, testSIDA, true)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := testLingerHost(t)
			token := h.cfg.QueryToken
			h.cfg.QueryToken = func(id uint32) (*runtime.UserToken, error) {
				if id == 3 { // another session of the same user
					id = 1
				}
				return token(id)
			}
			h.cfg.Sessions = func() ([]uint32, error) { return []uint32{1}, nil }
			mustAdmit(t, h, explicit(map[string]string{testSIDA: "enabled"}))
			entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var once sync.Once
			var starts atomic.Int32
			p := &fakeUserMgr{sid: testSIDA}
			p.alive.Store(true)
			h.cfg.Start = func(runtime.UserManagerSpec) (runtime.UserManagerProc, error) {
				starts.Add(1)
				once.Do(func() { close(entered) })
				<-release
				return p, nil
			}
			go func() {
				defer close(done)
				if !tc.linger {
					h.Logon(1)
				} else if _, err := h.EnableLinger(testSIDA); err != nil {
					t.Error(err)
				}
			}()
			awaitNativeWork(t, entered)
			tc.during(t, h)
			close(release)
			awaitNativeWork(t, done)
			if starts.Load() != 1 || h.Alive(testSIDA) != tc.kept || (p.kills.Load() == 0) != tc.kept {
				t.Fatalf("starts=%d running=%v kills=%d, want kept=%v", starts.Load(), h.Alive(testSIDA), p.kills.Load(), tc.kept)
			}
		})
	}
}

func mustAdmit(t *testing.T, h *UserHost, p UserAdmission) {
	t.Helper()
	if err := h.SetUserAdmission(p); err != nil {
		t.Error(err)
	}
}

func mustLinger(t *testing.T, h *UserHost, sid string, enable bool) {
	t.Helper()
	if _, err := h.mutateLingerRecord(sid, enable); err != nil {
		t.Error(err)
	}
}

// An event that finds no free place must not cost the lookup in progress.
func TestRefusedEventLeavesTheLookupInProgress(t *testing.T) {
	h, starts, _ := testUserHost(t, map[uint32]string{1: testSIDA}, nil)
	query := h.cfg.QueryToken
	entered, release := make(chan struct{}, maxNativeUserWork), make(chan struct{})
	h.cfg.QueryToken = func(id uint32) (*runtime.UserToken, error) {
		entered <- struct{}{}
		<-release
		return query(id)
	}
	for id := range uint32(maxNativeUserWork) {
		h.dispatchLogon(id+1, true)
		awaitNativeWork(t, entered)
	}
	h.Logon(1)
	close(release)
	waitCond(t, func() bool { return h.NativeWorkCount() == 0 })
	if starts.Load() != 1 || !h.Alive(testSIDA) {
		t.Fatal("a refused event ended the lookup in progress")
	}
}

// A pass meets the lookup of a session whose user already has a manager, or has
// a linger grant too.
func TestPassWaitsForTheUserOfASession(t *testing.T) {
	setup := func(t *testing.T) (h *UserHost, store *LingerStore, entered, release chan struct{}) {
		h, store = testLingerHost(t)
		h.cfg.Sessions = func() ([]uint32, error) { return []uint32{2}, nil }
		query := h.cfg.QueryToken
		entered, release = make(chan struct{}), make(chan struct{})
		h.cfg.QueryToken = func(id uint32) (*runtime.UserToken, error) {
			if id == 2 {
				close(entered)
				<-release
			}
			tok, err := query(1) // the same user in every session
			if tok != nil {
				tok.SessionID = id
			}
			return tok, err
		}
		return h, store, entered, release
	}
	t.Run("another session", func(t *testing.T) {
		h, _, entered, release := setup(t)
		h.Logon(1)
		h.mu.Lock()
		p := h.managers[sessionKey(testSIDA)].proc.(*fakeUserMgr)
		h.mu.Unlock()
		done := make(chan struct{})
		go func() { h.Reconcile(); close(done) }()
		awaitNativeWork(t, entered)
		h.Reconcile()
		close(release)
		awaitNativeWork(t, done)
		if !h.Alive(testSIDA) || p.kills.Load() != 0 {
			t.Fatal("the manager was stopped although its user has another session")
		}
	})
	t.Run("lingering user", func(t *testing.T) {
		h, store, entered, release := setup(t)
		if err := store.Put(runtime.LingerRecord{SID: testSIDA}); err != nil {
			t.Fatal(err)
		}
		h.dispatchLogon(2, true)
		awaitNativeWork(t, entered)
		h.StartLingering()
		if !h.alive(backgroundKey(testSIDA)) || h.alive(sessionKey(testSIDA)) {
			t.Fatal("the background manager waited for the lookup of a session")
		}
		close(release)
		waitCond(t, func() bool { return h.alive(sessionKey(testSIDA)) })
	})
}
