package manager

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
)

// testLevelHost is testLingerHost with no session admission and a full token for
// every account. Every launch is a manager of its own.
func testLevelHost(t *testing.T) *UserHost {
	h, _ := testLingerHost(t)
	mustAdmit(t, h, UserAdmission{Mode: "explicit"})
	h.cfg.Levels = &UserLevelPolicy{}
	h.cfg.FullToken = func(session uint32, sid string) (*runtime.UserToken, error) {
		return &runtime.UserToken{Info: runtime.UserInfo{SID: sid}, SessionID: session}, nil
	}
	return h
}

func allowSessionAdmin(h *UserHost, sids ...string) {
	accounts := make(map[string]bool)
	for _, sid := range sids {
		accounts[sid] = true
	}
	if h.cfg.Levels.apply(accounts, nil) {
		h.acceptUserLevels()
	}
}

func runningLevels(h *UserHost, sid string) []protocol.Level {
	var out []protocol.Level
	for _, level := range protocol.Levels {
		if h.alive(userKey{sid, level}) {
			out = append(out, level)
		}
	}
	return out
}

func TestEachGrantGivesOnlyItsLevel(t *testing.T) {
	grants := map[protocol.Level]func(*testing.T, *UserHost){
		protocol.LevelBackground: func(t *testing.T, h *UserHost) { mustLinger(t, h, testSIDA, true) },
		protocol.LevelSession: func(t *testing.T, h *UserHost) {
			mustAdmit(t, h, UserAdmission{Users: map[string]string{testSIDA: "enabled"}})
		},
		protocol.LevelSessionAdmin: func(_ *testing.T, h *UserHost) { allowSessionAdmin(h, testSIDA) },
	}
	pass := func(h *UserHost) { h.Reconcile(); h.StartLingering() }
	for level, grant := range grants {
		t.Run(string(level), func(t *testing.T) {
			h := testLevelHost(t)
			grant(t, h)
			pass(h) // nobody is signed in
			want := []protocol.Level(nil)
			if level == protocol.LevelBackground {
				want = []protocol.Level{level}
			}
			if got := runningLevels(h, testSIDA); !slices.Equal(got, want) {
				t.Fatalf("without a session %v, want %v", got, want)
			}
			h.cfg.Sessions = func() ([]uint32, error) { return []uint32{1, 2}, nil }
			pass(h)
			if got := runningLevels(h, testSIDA); !slices.Equal(got, []protocol.Level{level}) || h.Alive(testSIDB) {
				t.Fatalf("signed in %v, want %s only", got, level)
			}
		})
	}
	t.Run("all", func(t *testing.T) {
		h := testLevelHost(t)
		for _, level := range slices.Sorted(maps.Keys(grants)) {
			grants[level](t, h)
		}
		h.cfg.Sessions = func() ([]uint32, error) { return []uint32{1}, nil }
		pass(h)
		if got := runningLevels(h, testSIDA); len(got) != len(protocol.Levels) {
			t.Fatalf("running %v", got)
		}
		h.Logoff(1)
		if got := runningLevels(h, testSIDA); !slices.Equal(got, []protocol.Level{protocol.LevelBackground}) {
			t.Fatalf("after the sign-out %v", got)
		}
	})
}

// An account that has no token with full rights is not asked again on every pass.
func TestSessionAdminWithoutFullRightsIsRefusedOnce(t *testing.T) {
	h := testLevelHost(t)
	var asked atomic.Int32
	h.cfg.FullToken = func(uint32, string) (*runtime.UserToken, error) {
		asked.Add(1)
		return nil, fmt.Errorf("session 1: %w", runtime.ErrNoFullRights)
	}
	h.cfg.Sessions = func() ([]uint32, error) { return []uint32{1}, nil }
	allowSessionAdmin(h, testSIDA)
	for range 3 {
		h.Reconcile()
	}
	if asked.Load() != 1 || h.ManagerCount() != 0 {
		t.Fatalf("asked %d times, %d instances", asked.Load(), h.ManagerCount())
	}
	h.Logoff(1)
	h.Reconcile()
	if asked.Load() != 2 {
		t.Fatalf("asked %d times after a new sign-in", asked.Load())
	}
	allowSessionAdmin(h, testSIDA, testSIDB)
	h.Reconcile()
	if asked.Load() != 3 {
		t.Fatalf("asked %d times after a policy change", asked.Load())
	}
}

func TestSessionAdminRevokedDuringLaunchStopsAtAdoption(t *testing.T) {
	h := testLevelHost(t)
	allowSessionAdmin(h, testSIDA)
	p := &fakeUserMgr{sid: testSIDA}
	p.alive.Store(true)
	h.cfg.Start = func(runtime.UserManagerSpec) (runtime.UserManagerProc, error) {
		allowSessionAdmin(h)
		return p, nil
	}
	h.Logon(1)
	if p.Alive() || p.kills.Load() != 1 || h.ManagerCount() != 0 {
		t.Fatalf("alive=%v kills=%d instances=%d", p.Alive(), p.kills.Load(), h.ManagerCount())
	}
}

func TestSessionAdminRevocationIsANormalStop(t *testing.T) {
	h := testLevelHost(t)
	mustAdmit(t, h, UserAdmission{Users: map[string]string{testSIDA: "enabled"}})
	allowSessionAdmin(h, testSIDA)
	admin := newStoppable(testSIDA, false)
	launch := h.cfg.Start
	h.cfg.Start = func(spec runtime.UserManagerSpec) (runtime.UserManagerProc, error) {
		if slices.Contains(spec.ExtraArgs, string(protocol.LevelSessionAdmin)) {
			return admin, nil
		}
		return launch(spec)
	}
	h.Logon(1)
	allowSessionAdmin(h)
	waitCond(t, func() bool { return !h.alive(sessionAdminKey(testSIDA)) && h.ManagerCount() == 1 })
	if admin.asked.Load() != 1 || admin.aliveAtKill.Load() || !h.alive(sessionKey(testSIDA)) {
		t.Fatalf("asked %d, terminated alive %v", admin.asked.Load(), admin.aliveAtKill.Load())
	}
}

func TestLaunchNamesLevelStoreAndLogon(t *testing.T) {
	h := testLevelHost(t)
	mustLinger(t, h, testSIDA, true)
	allowSessionAdmin(h, testSIDA)
	h.cfg.PrepareStore = func(_ context.Context, sid string, level protocol.Level, tok *runtime.UserToken) (string, error) {
		if tok == nil || tok.Info.SID != sid {
			t.Errorf("store prepared with token %+v", tok)
		}
		return `C:\stores\` + string(level), nil
	}
	logon := h.cfg.LingerToken
	h.cfg.LingerToken = func(rec runtime.LingerRecord) (*runtime.UserToken, error) {
		tok, err := logon(rec)
		tok.Source = runtime.LingerTokenPathS4U
		return tok, err
	}
	var mu sync.Mutex
	args := make(map[string][]string)
	launch := h.cfg.Start
	h.cfg.Start = func(spec runtime.UserManagerSpec) (runtime.UserManagerProc, error) {
		mu.Lock()
		args[spec.ExtraArgs[1]] = spec.ExtraArgs
		mu.Unlock()
		return launch(spec)
	}
	h.Logon(1)
	h.StartLingering()
	for level, logon := range map[protocol.Level][]string{protocol.LevelBackground: {"s4u", "0"}, protocol.LevelSessionAdmin: {"session", "1"}} {
		h.mu.Lock()
		id := h.managers[userKey{testSIDA, level}].id
		h.mu.Unlock()
		want := []string{"--level", string(level), "--instance", id, "--logon", logon[0], "--logon-session", logon[1], "--base-dir", `C:\stores\` + string(level)}
		if !slices.Equal(args[string(level)], want) {
			t.Errorf("%s: %q, want %q", level, args[string(level)], want)
		}
	}
}

func TestRefusedStoreStartsNothing(t *testing.T) {
	h := testLevelHost(t)
	mustLinger(t, h, testSIDA, true)
	h.cfg.PrepareStore = func(context.Context, string, protocol.Level, *runtime.UserToken) (string, error) {
		return "", &runtime.StoreRefusedError{SID: testSIDA, Level: protocol.LevelBackground, Err: errors.New("foreign owner")}
	}
	h.cfg.Start = func(runtime.UserManagerSpec) (runtime.UserManagerProc, error) {
		t.Error("launched without a store")
		return nil, errors.New("unexpected")
	}
	h.StartLingering()
	if r := h.RecoveryStatus(); len(r) != 1 || r[0].State != "waiting" || r[0].Error == "" {
		t.Fatalf("status %+v", r)
	}
}

// The limit is of accounts: a known one may have every level, a new one waits.
func TestUserCapacityCountsAccounts(t *testing.T) {
	h := testLevelHost(t)
	account := func(i int) string { return fmt.Sprintf("S-1-5-21-1-2-3-%d", 6000+i) }
	h.cfg.QueryToken = func(id uint32) (*runtime.UserToken, error) {
		return &runtime.UserToken{Info: runtime.UserInfo{SID: account(int(id))}, SessionID: id}, nil
	}
	users := make(map[string]string)
	for i := range maxTrackedUserAccounts + 1 {
		users[account(i)] = "enabled"
	}
	mustAdmit(t, h, UserAdmission{Users: users})
	for i := range maxTrackedUserAccounts + 1 {
		h.Logon(uint32(i))
	}
	allowSessionAdmin(h, account(0), account(maxTrackedUserAccounts))
	h.startSessionAdmins()
	if got := runningLevels(h, account(0)); len(got) != 2 {
		t.Errorf("a tracked account runs %v", got)
	}
	if h.Alive(account(maxTrackedUserAccounts)) || h.ManagerCount() != maxTrackedUserAccounts+1 {
		t.Errorf("%d managers of more accounts than allowed", h.ManagerCount())
	}
	if got := levelState(h, account(maxTrackedUserAccounts), protocol.LevelSession); got.State != protocol.LevelStateWaiting || got.Code != protocol.LevelCodeCapacity {
		t.Errorf("the account without room: %+v", got)
	}
}

// A sign-in is judged with all grants known: the session manager of an account
// that lingers does not stand in for its background manager.
func TestGrantsAreKnownBeforeTheFirstSession(t *testing.T) {
	h := testLevelHost(t)
	mustAdmit(t, h, UserAdmission{Users: map[string]string{testSIDA: "enabled"}})
	if err := h.store.Put(runtime.LingerRecord{SID: testSIDA}); err != nil {
		t.Fatal(err)
	}
	if err := h.LoadGrants(); err != nil || h.ManagerCount() != 0 {
		t.Fatalf("%d managers, %v", h.ManagerCount(), err)
	}
	h.Logon(1)
	if s := h.decisionSnapshot(); !h.alive(sessionKey(testSIDA)) || len(s.instances) != 0 {
		t.Fatalf("instances %+v", s.instances)
	}
}
