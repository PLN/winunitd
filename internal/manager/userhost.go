package manager

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/timers"
)

// UserHostConfig launches user managers from the system daemon.
// Production QueryToken is WTSQueryUserToken (interactive). Linger uses
// trusted-LSA S4U first, then an optional named CredMan/LSA URI on the
// linger record only when S4U is insufficient for outbound network creds.
type UserHostConfig struct {
	Admission      UserAdmission
	AdmissionError error // why the policy file could not be loaded, for status
	ProbeUserUnits func(*runtime.UserToken) (bool, error)
	// Levels allows session-admin managers. Without it, or without FullToken,
	// there are none.
	Levels *UserLevelPolicy
	// FullToken is runtime.QueryFullUserToken: the token of a session-admin
	// manager in the session where the account is signed in.
	FullToken func(session uint32, sid string) (*runtime.UserToken, error)
	// BorrowToken, if set, is runtime.BorrowSessionToken: the logon of a
	// background manager when LingerToken fails and the account is signed in.
	BorrowToken func(sid string) (*runtime.UserToken, error)
	// FullRights, if set, reports whether a token has Administrators enabled.
	FullRights func(*runtime.UserToken) (bool, error)
	// PrepareStore, if set, returns the base directory for one launch. It may
	// take minutes. See runtime.UserStores.
	PrepareStore func(ctx context.Context, sid string, level protocol.Level, tok *runtime.UserToken) (string, error)
	Exe          string
	ExtraArgs    []string
	Daemon       *runtime.DaemonJob
	QueryToken   runtime.TokenSource
	CloseToken   func(*runtime.UserToken) error
	Start        runtime.UserManagerLauncher
	Sessions     runtime.SessionEnumerator
	LingerDir    string
	// BeforeLingerChange, if set, is called before a linger record is written or
	// removed. Its error refuses the change.
	BeforeLingerChange func() error
	ListLinger         func() ([]runtime.LingerRecord, error)
	Lookup             runtime.AccountLookup
	LingerToken        runtime.LingerTokenFunc
	Logf               func(string, ...any)
	Now                func() time.Time
	// OpenLevelFiles, if set, opens the state files. LoadGrants begins to publish
	// them, and every launch is announced there first.
	OpenLevelFiles func() (LevelFiles, error)
	// Answers, if set, returns nil when the manager launched as instance answers
	// on the pipe of its level.
	Answers func(ctx context.Context, sid string, level protocol.Level, instance string) error
	// OnSessionLogoff, if set, is called first for every logoff Listen
	// receives, before the host's own handling. The system manager uses it to
	// end invocations on that session's logon. It must not block.
	OnSessionLogoff func(sessionID uint32)
	// AdmissionHold, when non-empty, stops every user-manager launch:
	// session admission, reconciliation and linger starts. Policy changes,
	// revocation and cleanup remain available. See manager Config.
	AdmissionHold string
	// StopLimit is how long a manager may take to stop after it was asked.
	// Zero selects runtime.UserManagerStopLimit.
	StopLimit time.Duration
	// ReportStop, if set, records a manager that did not stop in order while
	// the host is open. TakeStopReports returns those of a shutdown.
	ReportStop func(reason string)
}

// UserHost keeps one manager per account and level. A linger record gives the
// account its background manager. Its first sign-in starts the levels that live
// in a session, where they are allowed; its last sign-out ends them.
type UserHost struct {
	hostID               string
	instanceSequence     uint64
	admission            UserAdmission
	admissionRevision    uint64
	admissionError       string
	closed               bool
	life                 context.Context // ends when the host closes
	endLife              context.CancelFunc
	stopBy               time.Time // of all managers, once closed
	stopReports          []error   // of the shutdown, until taken
	ops                  unitOps
	stops                stopSet
	cfg                  UserHostConfig
	store                *LingerStore
	lingerIO             sync.Mutex // filesystem observation/mutation, never a decision lock
	lingerRecords        map[string]runtime.LingerRecord
	lingerRevision       uint64
	lingerKnown          bool
	lingerError          string
	mu                   sync.Mutex
	managers             map[userKey]*userInstance
	sessions             map[uint32]*userSignIn // by session ID; nil without a user
	sessionRequests      map[uint32]uint64
	sessionObservations  map[uint32]userSessionObservation
	nextSessionRequest   uint64
	lastReconcileSession uint32
	nativeWork           map[*userNativeWork]struct{}
	idleDispatch         *userIdleDispatch
	// sessionsKnown is whether every session was looked at once since the start.
	// Until then the host cannot say that nobody is signed in.
	sessionsKnown bool
	started       time.Time
	// publishing is whether the state files are kept; they are stale after a
	// change until the one writer has copied it. The files themselves are under
	// their own lock.
	publishing, filesStale, filesWriting bool
	files                                levelFiles
}

type userInstance struct {
	id                string
	key               userKey
	admissionRevision uint64
	lingerRevision    uint64
	userLogon
	// lender is the sign-in that a background manager borrows. The manager ends
	// with it, whatever the grant.
	lender    *userSignIn
	pid       int
	launching bool // accepted, and the launcher has not returned
	ready     bool // it has answered
	uncertain bool
	code      string // of err, one of protocol.LevelCode*
	err       string
	// oldName is whether this session manager has the pipe name without a
	// level: no background manager wanted it at some moment of its run.
	oldName      bool
	proc         runtime.UserManagerProc
	restartDelay time.Duration
	nextStart    time.Time
	startedAt    time.Time
	// aliveAt is the last time a liveness check saw proc running. Recovery
	// counts only startedAt..aliveAt as running time, never time after exit.
	aliveAt time.Time
	// A manager is asked to stop once; stopBy is zero when that was not possible.
	stopAsked bool
	stopBy    time.Time
	// stopDue is when the stop, begun at the first cleanup, is overdue.
	stopDue time.Time
}

// NewUserHost creates a host. Call Listen after the system manager is up.
func NewUserHost(cfg UserHostConfig) *UserHost {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.QueryToken == nil {
		cfg.QueryToken = runtime.QueryUserToken
	}
	if cfg.CloseToken == nil {
		cfg.CloseToken = (*runtime.UserToken).Close
	}
	if cfg.Start == nil {
		cfg.Start = runtime.StartUserManager
	}
	if cfg.Sessions == nil {
		cfg.Sessions = runtime.InteractiveSessions
	}
	if cfg.Lookup == nil {
		cfg.Lookup = runtime.LookupAccountName
	}
	if cfg.LingerToken == nil {
		cfg.LingerToken = runtime.ObtainLingerToken
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.StopLimit == 0 {
		cfg.StopLimit = runtime.UserManagerStopLimit
	}
	policy, err := cfg.Admission.validated()
	if err != nil {
		cfg.Logf("user admission: %v", err)
		policy, _ = (UserAdmission{}).validated()
	}
	if cfg.ProbeUserUnits == nil {
		cfg.ProbeUserUnits = runtime.UserUnitFilesPresent
	}
	if cfg.Exe == "" {
		if exe, err := os.Executable(); err == nil {
			cfg.Exe = exe
		}
	}
	h := &UserHost{
		hostID:              rand.Text(),
		started:             cfg.Now(),
		admission:           policy,
		admissionError:      cutText(waitFailMessage(cfg.AdmissionError), maxAdmissionErrorBytes),
		cfg:                 cfg,
		managers:            make(map[userKey]*userInstance),
		sessions:            make(map[uint32]*userSignIn),
		sessionRequests:     make(map[uint32]uint64),
		sessionObservations: make(map[uint32]userSessionObservation),
		lingerRecords:       make(map[string]runtime.LingerRecord),
	}
	h.life, h.endLife = context.WithCancel(context.Background())
	if cfg.LingerDir != "" {
		h.store = OpenLingerStore(cfg.LingerDir)
	}
	return h
}

// LoadGrants reads the linger records and then writes the first state files. The
// service calls it before it watches sessions, so that nothing is decided or
// reported without every grant.
func (h *UserHost) LoadGrants() error {
	var err error
	if h.store != nil {
		work, busy := h.acceptUserWorkClass(userWorkLingerScan)
		if busy != nil {
			return busy
		}
		_, err = h.refreshLingerRecords()
		_ = h.finishNativeUserWork(work, nil)
	}
	if h.cfg.OpenLevelFiles != nil && h.cfg.AdmissionHold == "" {
		h.publishLevels()
		h.mu.Lock()
		h.publishing = true
		h.levelsChangedLocked()
		h.mu.Unlock()
	}
	return err
}

// Listen consumes session changes until ctx is done.
func (h *UserHost) Listen(ctx context.Context, ch <-chan runtime.SessionChange) {
	if h == nil || ch == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case sc, ok := <-ch:
			if !ok {
				return
			}
			if sc.Logon {
				h.dispatchLogon(sc.SessionID, true)
			} else {
				if h.cfg.OnSessionLogoff != nil {
					h.cfg.OnSessionLogoff(sc.SessionID)
				}
				h.queueAccountCleanup(h.recordLogoff(sc.SessionID))
			}
		}
	}
}

// Reconcile repairs missed session notifications and recovers exited managers.
// An enumeration that overlaps a newer session/policy decision is discarded.
func (h *UserHost) Reconcile() {
	if h == nil || h.cfg.Sessions == nil {
		return
	}
	work, err := h.acceptUserWorkClass(userWorkReconcile)
	if err != nil {
		return
	}
	h.reconcileAccepted(work)
}

func (h *UserHost) scheduleReconcile() {
	h.mu.Lock()
	h.levelsChangedLocked() // repeats writes that failed
	h.mu.Unlock()
	work, err := h.acceptUserWorkClass(userWorkReconcile)
	if err != nil {
		return
	}
	go func() {
		h.reconcileAccepted(work)
		h.StartLingering()
	}()
}

func (h *UserHost) reconcileAccepted(work *userNativeWork) {
	// The place is held only up to the enumeration. A lookup that hangs keeps
	// its own place, and the next pass goes on beside it.
	release := sync.OnceFunc(func() { _ = h.finishNativeUserWork(work, nil) })
	defer release()
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), time.Second)
	if err := h.cleanupNativeUserWork(cleanupCtx); err != nil {
		h.cfg.Logf("retry user token cleanup: %v", err)
	}
	cancelCleanup()
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	tracked := slices.Collect(maps.Keys(h.managers))
	h.mu.Unlock()
	for _, key := range tracked {
		h.releaseExited(key)
	}
	h.mu.Lock()
	epoch, revision := h.nextSessionRequest, h.admissionRevision
	h.mu.Unlock()
	ids, err := h.cfg.Sessions()
	if err == nil && len(ids) > runtime.MaxInteractiveSessions {
		err = fmt.Errorf("session enumeration exceeds limit %d", runtime.MaxInteractiveSessions)
	}
	if err != nil {
		h.cfg.Logf("enumerate sessions: %v", err)
		return
	}
	requests, tracked := h.acceptUserSessions(ids, epoch, revision)
	release()
	if asked := h.dispatchReconcileRequests(requests); asked && requests != nil {
		h.mu.Lock()
		if !h.sessionsKnown && !h.sessionUserUnknownLocked() {
			h.sessionsKnown = true
			h.levelsChangedLocked()
		}
		h.mu.Unlock()
	}
	// Query current sessions first: a replacement session for the same
	// account must be recorded before deciding whether its manager is idle.
	for _, key := range tracked {
		h.stopIdleUser(key)
	}
	h.startSessionAdmins()
}

// StartLingering starts the background managers that linger records ask for and
// that do not run (S4U / named store).
func (h *UserHost) StartLingering() {
	if h == nil || h.store == nil {
		return
	}
	work, err := h.acceptUserWorkClass(userWorkLingerScan)
	if err != nil {
		return
	}
	recs, err := h.refreshLingerRecords()
	_ = h.finishNativeUserWork(work, nil)
	if err != nil {
		h.cfg.Logf("list linger records: %v", err)
	}
	// Side by side: a logon that hangs, for example without a domain
	// controller, holds up neither the other users nor the next pass.
	due := slices.DeleteFunc(recs, func(rec runtime.LingerRecord) bool {
		key := userKey{rec.SID, protocol.LevelBackground}
		h.mu.Lock()
		starting := h.startingLocked(key)
		h.mu.Unlock()
		return starting || h.observeRunning(key)
	})
	h.dispatchNativeUserWork(len(due), func(i int, work *userNativeWork, done func()) {
		go func() {
			defer done()
			if err := h.startLingerAccepted(due[i], work); err != nil && !quietStartError(err) {
				h.cfg.Logf("start lingering user manager %s: %v", due[i].SID, err)
			}
		}()
	})
}

// Logon records who is signed in to the session and starts that account's
// session manager if it is allowed one and none is running.
func (h *UserHost) Logon(sessionID uint32) {
	h.dispatchLogon(sessionID, false)
}

// Reserve native work before spawning. Notification storms cannot accumulate
// unadmitted goroutines, and a blocked token lookup cannot hide later logoff.
func (h *UserHost) dispatchLogon(sessionID uint32, asynchronous bool) {
	if h == nil {
		return
	}
	request, work, err := h.acceptSessionRequest(sessionID)
	if err != nil {
		h.cfg.Logf("%v", err)
		return
	}
	if work == nil {
		return
	}
	if asynchronous {
		go h.queryAcceptedUserLogon(sessionID, request, work)
	} else {
		h.queryAcceptedUserLogon(sessionID, request, work)
	}
}

func (h *UserHost) queryAcceptedUserLogon(sessionID uint32, request uint64, work *userNativeWork) {
	var others sync.WaitGroup
	defer others.Wait() // after this lookup gave back its place
	defer h.finishSessionRequest(sessionID, request)
	var tok *runtime.UserToken
	defer func() {
		if err := h.finishNativeUserWork(work, tok); err != nil {
			h.cfg.Logf("session %d token cleanup: %v", sessionID, err)
		}
	}()
	now := h.cfg.Now()
	h.mu.Lock()
	if h.closed || h.sessionRequests[sessionID] != request {
		h.mu.Unlock()
		return
	}
	if known := h.sessions[sessionID]; known != nil {
		inst := h.managers[userKey{known.sid, protocol.LevelSession}]
		if inst != nil && inst.proc == nil && now.Before(inst.nextStart) {
			h.mu.Unlock()
			return
		}
	}
	revision := h.admissionRevision
	policy := h.admission
	work.launching = fmt.Sprintf("user logon of session %d", sessionID)
	h.mu.Unlock()
	origin := userSessionOrigin{session: sessionID, request: request, revision: revision}
	var err error
	tok, err = h.cfg.QueryToken(sessionID)
	if errors.Is(err, runtime.ErrNoSessionUser) {
		h.acceptNoUser(origin) // as at the sign-in screen
		return
	}
	if err != nil {
		h.recordSessionFailure(origin, "", "token-profile", err)
		h.cfg.Logf("session %d: %v", sessionID, err)
		return
	}
	if tok == nil {
		h.recordSessionFailure(origin, "", "token-profile", errors.New("user token is unavailable"))
		h.cfg.Logf("session %d: missing user token", sessionID)
		return
	}
	sid := tok.Info.SID
	if sid == "" {
		sid = h.sidFromToken(tok)
	}
	if !protocol.ValidSID(sid) {
		h.recordSessionFailure(origin, "", "identity", errors.New("user token has an invalid SID"))
		h.cfg.Logf("session %d: invalid SID %q", sessionID, sid)
		return
	}
	signIn, fresh, err := h.acceptSignIn(origin, sid)
	if err != nil {
		h.cfg.Logf("%v", err)
	}
	if signIn == nil {
		return
	}
	if fresh {
		// Beside this start, which can take long. Without a free place, or when
		// it fails, the next pass sees to it.
		others.Go(func() { h.startSessionAdmin(signIn) })
		others.Go(func() { h.wakeBackground(signIn) })
	}
	allow, probe := policy.decision(sid)
	if probe {
		allow, err = h.cfg.ProbeUserUnits(tok)
		if err != nil {
			h.recordSessionFailure(origin, sid, "admission-probe", err)
			h.cfg.Logf("user admission probe: %v", err)
			return
		}
		h.mu.Lock()
		if signIn.noUnits == allow {
			signIn.noUnits = !allow
			h.levelsChangedLocked()
		}
		h.mu.Unlock()
	}
	h.clearSessionFailure(origin)
	if !allow {
		return
	}

	// From here on the sign-in and the policy decide, not the request: a later
	// event for the same sign-in must not end a start that is still wanted.
	start := &userStart{key: userKey{sid, protocol.LevelSession}, signIn: signIn, probed: probe}
	if err := h.acceptStart(work, start, ""); err != nil {
		if !quietStartError(err) {
			h.cfg.Logf("start user manager %s: %v", start.key, err)
		}
		return
	}
	if err := h.ensureRunning(work, tok); err != nil {
		h.cfg.Logf("start user manager %s: %v", start.key, err)
		return
	}
	h.cfg.Logf("user manager %s started (session %d)", start.key, sessionID)
}

func (h *UserHost) sidFromToken(tok *runtime.UserToken) string {
	if tok == nil {
		return ""
	}
	return tok.Info.SID
}

// Logoff records that a session ended and stops the managers of its account
// that nothing holds any more.
func (h *UserHost) Logoff(sessionID uint32) {
	if h == nil {
		return
	}
	sid := h.recordLogoff(sessionID)
	if sid == "" {
		return
	}
	for _, level := range protocol.Levels {
		key := userKey{sid, level}
		if err := h.stopUser(context.Background(), key, true); err != nil {
			h.cfg.Logf("stop user manager %s: %v", key, err)
		}
	}
}

func (h *UserHost) lingeringLocked(sid string) bool {
	_, present := h.lingerRecords[sid]
	return present
}

// Lingering reports whether sid has a linger record.
func (h *UserHost) Lingering(sid string) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lingeringLocked(sid)
}

// LingerCount is the number of validated, accepted linger records.
func (h *UserHost) LingerCount() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.lingerRecords)
}

// EnableLinger writes the linger record and starts the background manager if it
// is not running. The other levels are not affected.
func (h *UserHost) EnableLinger(user string) (*protocol.LingerResult, error) {
	if h == nil {
		return nil, protocol.ErrFailed("user host is not configured")
	}
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return nil, protocol.ErrFailed("user host is shutting down or closed")
	}
	if h.store == nil {
		return nil, protocol.ErrFailed("linger store is not configured")
	}
	rec, err := h.mutateLingerRecord(user, true)
	if err != nil {
		return nil, lingerMutationError(err)
	}
	if !h.alive(userKey{rec.SID, protocol.LevelBackground}) {
		if err := h.startLinger(rec); err != nil {
			h.cfg.Logf("enable-linger start %s: %v", rec.SID, err)
		}
	}
	return &protocol.LingerResult{SID: rec.SID, User: rec.Name, Lingering: true}, nil
}

// DisableLinger removes the linger record, stops the background manager and
// waits for that. The other levels are not affected.
func (h *UserHost) DisableLinger(user string) (*protocol.LingerResult, error) {
	if h == nil {
		return nil, protocol.ErrFailed("user host is not configured")
	}
	if h.store == nil {
		return nil, protocol.ErrFailed("linger store is not configured")
	}
	rec, err := h.mutateLingerRecord(user, false)
	if err != nil {
		return nil, lingerMutationError(err)
	}

	result := &protocol.LingerResult{SID: rec.SID, User: rec.Name, Lingering: false}
	ctx, cancel := h.stopContext(context.Background())
	defer cancel()
	if err := h.stopUser(ctx, userKey{rec.SID, protocol.LevelBackground}, true); err != nil {
		return result, protocol.ErrFailed(err.Error())
	}
	return result, nil
}

// Accepted account lookup and record persistence stay visible to shutdown, even
// before an account is known. Subsequent launch admission separately rechecks closure.
func (h *UserHost) mutateLingerRecord(user string, enable bool) (runtime.LingerRecord, error) {
	class := userWorkAdmission
	if !enable {
		class = userWorkRevocation
	}
	work, err := h.acceptUserWorkClass(class)
	if err != nil {
		return runtime.LingerRecord{}, err
	}
	defer h.finishNativeUserWork(work, nil)
	h.lingerIO.Lock()
	defer h.lingerIO.Unlock()
	rec, err := h.resolve(user)
	if err != nil {
		return rec, err
	}
	if h.cfg.BeforeLingerChange != nil {
		if err := h.cfg.BeforeLingerChange(); err != nil {
			return rec, err
		}
	}
	if enable {
		err = h.store.Put(rec)
	} else {
		err = h.store.Delete(rec.SID)
	}
	if err == nil {
		h.acceptLingerMutation(rec, enable)
	}
	return rec, err
}

func lingerMutationError(err error) error {
	var rpcErr *protocol.Error
	if errors.As(err, &rpcErr) && rpcErr.Code == protocol.CodeBusy {
		return rpcErr
	}
	return protocol.ErrFailed(err.Error())
}

func (h *UserHost) resolve(user string) (runtime.LingerRecord, error) {
	user = strings.TrimSpace(user)
	if user == "" {
		return runtime.LingerRecord{}, fmt.Errorf("user name required")
	}
	if protocol.ValidSID(user) {
		rec := runtime.LingerRecord{SID: user}
		if h.cfg.Lookup != nil {
			if info, err := h.cfg.Lookup(user); err == nil {
				if info.SID != "" {
					rec.SID = info.SID
				}
				rec.Name = runtime.FormatAccount(info)
			}
		}
		if existing, err := h.store.Get(rec.SID); err == nil {
			rec.CredentialURI = existing.CredentialURI
			if rec.Name == "" {
				rec.Name = existing.Name
			}
		}
		return rec, nil
	}
	if h.cfg.Lookup == nil {
		return runtime.LingerRecord{}, fmt.Errorf("cannot resolve user %q", user)
	}
	info, err := h.cfg.Lookup(user)
	if err != nil {
		return runtime.LingerRecord{}, err
	}
	if !protocol.ValidSID(info.SID) {
		return runtime.LingerRecord{}, fmt.Errorf("lookup of %q returned invalid SID %q", user, info.SID)
	}
	rec := runtime.LingerRecord{SID: info.SID, Name: runtime.FormatAccount(info)}
	if rec.Name == "" {
		rec.Name = user
	}
	if existing, err := h.store.Get(rec.SID); err == nil {
		rec.CredentialURI = existing.CredentialURI
	}
	return rec, nil
}

func (h *UserHost) startLinger(rec runtime.LingerRecord) error {
	work, err := h.acceptNativeUserWork()
	if err != nil {
		return err
	}
	return h.startLingerAccepted(rec, work)
}

func (h *UserHost) startLingerAccepted(rec runtime.LingerRecord, work *userNativeWork) (startErr error) {
	var tok *runtime.UserToken
	defer func() { startErr = errors.Join(startErr, h.finishNativeUserWork(work, tok)) }()
	if h.cfg.LingerToken == nil {
		return runtime.ErrNoLingerToken
	}
	start := &userStart{key: userKey{rec.SID, protocol.LevelBackground}}
	h.releaseExited(start.key)
	h.mu.Lock()
	err := fmt.Errorf("linger record is no longer current")
	if current, present := h.lingerRecords[rec.SID]; h.closed || present && current == rec {
		err = h.acceptStartLocked(work, start, "user manager "+start.key.String())
	}
	h.mu.Unlock()
	if err != nil {
		return err
	}
	tok, err = h.backgroundToken(start, rec)
	h.setLaunching(work, "")
	if err != nil {
		h.recordTokenFailure(start, err)
		return err
	}
	if tok != nil {
		if tok.Source != "" {
			h.cfg.Logf("linger token for %s via %s", rec.SID, tok.Source)
		}
	}
	return h.ensureRunning(work, tok)
}

// ensureRunning launches the manager of work's accepted start with tok, unless it
// runs already.
func (h *UserHost) ensureRunning(work *userNativeWork, tok *runtime.UserToken) error {
	start, key := work.start, work.start.key
	unlock, available := h.ops.tryLock(key.String())
	if !available {
		return protocol.ErrBusy()
	}
	defer unlock()
	h.mu.Lock()
	work.gated = true
	h.mu.Unlock()
	inst, err := h.inspectUserLaunch(start)
	if err != nil {
		return err
	}
	// The gate retains this instance while liveness is observed outside h.mu.
	if inst != nil && inst.proc != nil {
		sampled := h.cfg.Now()
		if inst.proc.Alive() {
			h.observeUserAlive(inst, inst.proc, sampled)
			return nil
		}
		if err := h.cleanupUserInstance(context.Background(), inst, true); err != nil {
			return err
		}
	}
	logon := h.logonOf(key.level, tok)
	h.setLaunching(work, "user manager "+key.String())
	defer h.setLaunching(work, "")
	inst, err = h.acceptUserLaunch(start, logon)
	if err != nil {
		return err
	}
	args, err := h.prepareLaunch(start, inst, tok)
	if err != nil {
		h.applyUserLaunch(start, inst, nil, err)
		return err
	}
	spec := runtime.UserManagerSpec{
		SID: key.sid, Token: tok, Exe: h.cfg.Exe,
		ExtraArgs: args, Daemon: h.cfg.Daemon,
		LoadProfile: true,
	}
	proc, err := h.cfg.Start(spec)
	h.setLaunching(work, "")
	superseded := h.applyUserLaunch(start, inst, proc, err)
	if err != nil {
		return err
	}
	if proc == nil {
		return fmt.Errorf("user manager launcher returned no process")
	}
	if superseded {
		return errors.Join(fmt.Errorf("user manager launch superseded"), h.killUserInstance(context.Background(), inst))
	}
	if h.cfg.Answers != nil {
		go h.awaitAnswer(inst, proc)
	}
	return nil
}

// prepareLaunch does what must be done before the manager's process exists and
// returns its arguments. The instance is accepted, so a shutdown waits for it.
func (h *UserHost) prepareLaunch(start *userStart, inst *userInstance, tok *runtime.UserToken) ([]string, error) {
	args := append(slices.Clone(h.cfg.ExtraArgs), "--level", string(inst.key.level), "--instance", inst.id)
	if inst.logon != "" {
		args = append(args, "--logon", inst.logon, "--logon-session", strconv.FormatUint(uint64(inst.session), 10))
	}
	if h.cfg.PrepareStore != nil {
		dir, err := h.cfg.PrepareStore(h.life, inst.key.sid, inst.key.level, tok)
		if err != nil {
			return nil, err
		}
		args = append(args, "--base-dir", dir)
	}
	if err := h.announceLaunch(inst); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || !h.startWantedLocked(start) {
		return nil, errStartUnwanted
	}
	return args, nil
}

// stopUser serializes with accepted launches and rechecks the idle policy after
// acquiring the operation lock. A concurrent logon cannot lose its replacement.
func (h *UserHost) stopUser(ctx context.Context, key userKey, onlyIdle bool) error {
	unlock, err := h.ops.lockContext(ctx, key.String())
	if err != nil {
		return fmt.Errorf("user manager %s: its start or stop in progress did not finish: %w", key, err)
	}
	defer unlock()
	return h.stopUserLocked(ctx, key, onlyIdle)
}

// Caller owns the manager's gate.
func (h *UserHost) stopUserLocked(ctx context.Context, key userKey, onlyIdle bool) error {
	h.mu.Lock()
	inst := h.managers[key]
	// A later logon cannot cancel cleanup that already started. Finish the
	// retained obligation before reconciliation may create its replacement.
	if onlyIdle && !h.closed && (inst == nil || !inst.uncertain && h.mayKeepLocked(inst)) {
		h.mu.Unlock()
		return nil
	}
	h.mu.Unlock()
	return h.killUserInstance(ctx, inst)
}

// Caller owns the manager's gate; failed or pending kills keep the record.
func (h *UserHost) killUserInstance(ctx context.Context, inst *userInstance) error {
	return h.cleanupUserInstance(ctx, inst, false)
}

func (h *UserHost) cleanupUserInstance(ctx context.Context, inst *userInstance, retainRecovery bool) error {
	if inst == nil {
		return nil
	}
	if inst.proc == nil {
		h.applyUserCleanup(inst, nil, retainRecovery)
		return nil
	}
	proc := h.acceptUserCleanup(inst)
	err := h.stops.wait(ctx, timers.DefaultClock(), stopKey{user: proc}, h.cfg.StopLimit+userStopSettle, func() error {
		return h.endUserManager(inst, proc)
	})
	if err != nil && ctx.Err() != nil {
		err = fmt.Errorf("the stop of user manager %s has not finished: %w", inst.key, err)
		h.mu.Lock()
		overdue := !time.Now().Before(inst.stopDue)
		h.mu.Unlock()
		if !overdue {
			return err // the caller's time is up, not that of the stop
		}
	}
	h.applyUserCleanup(inst, err, retainRecovery)
	return err
}

// Alive reports whether a manager of the account is running, at any level.
func (h *UserHost) Alive(sid string) bool {
	for _, level := range protocol.Levels {
		if h.alive(userKey{sid, level}) {
			return true
		}
	}
	return false
}

func (h *UserHost) alive(key userKey) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	var proc runtime.UserManagerProc
	if inst := h.managers[key]; inst != nil {
		proc = inst.proc
	}
	h.mu.Unlock()
	return proc != nil && proc.Alive()
}

// observeRunning is alive that also records the observation for recovery.
func (h *UserHost) observeRunning(key userKey) bool {
	h.mu.Lock()
	inst := h.managers[key]
	var proc runtime.UserManagerProc
	if inst != nil {
		proc = inst.proc
	}
	h.mu.Unlock()
	if proc == nil {
		return false
	}
	sampled := h.cfg.Now()
	if !proc.Alive() {
		return false
	}
	h.observeUserAlive(inst, proc, sampled)
	return true
}

// Running returns the accounts with a live manager.
func (h *UserHost) Running() []string {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	procs := make(map[userKey]runtime.UserManagerProc, len(h.managers))
	for key, inst := range h.managers {
		if inst.proc != nil {
			procs[key] = inst.proc
		}
	}
	h.mu.Unlock()
	var out []string
	for key, proc := range procs {
		if !slices.Contains(out, key.sid) && proc.Alive() {
			out = append(out, key.sid)
		}
	}
	return out
}

// Close requests bounded shutdown and logs unresolved cleanup. Shutdown exposes
// the error to callers that must prove termination before proceeding.
func (h *UserHost) Close() {
	if h == nil {
		return
	}
	ctx, cancel := h.stopContext(context.Background())
	defer cancel()
	if err := h.Shutdown(ctx); err != nil {
		h.cfg.Logf("user host shutdown: %v", err)
	}
}

// Shutdown closes admission, drains accepted launches, and retains failed cleanup
// for a later retry. The supplied context bounds waits across all user managers.
func (h *UserHost) Shutdown(ctx context.Context) error {
	if h == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	h.mu.Lock()
	h.sealShutdownLocked()
	h.mu.Unlock()
	for {
		var ownsPass atomic.Bool
		err := h.stops.wait(ctx, timers.DefaultClock(), stopKey{userShutdown: h}, 0, func() error {
			ownsPass.Store(true)
			return h.shutdownPass(ctx)
		})
		if ctx.Err() == nil && !ownsPass.Load() && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			continue
		}
		return errors.Join(err, ctx.Err())
	}
}

// ManagerCount is the number of tracked user managers (live or not yet reaped).
func (h *UserHost) ManagerCount() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.managers)
}

func (h *UserHost) String() string {
	if h == nil {
		return "userhost<nil>"
	}
	return fmt.Sprintf("userhost managers=%d lingering=%d", h.ManagerCount(), h.LingerCount())
}
