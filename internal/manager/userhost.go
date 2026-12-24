package manager

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/timers"
)

// UserHostConfig launches per-SID user managers from the system daemon.
// Production QueryToken is WTSQueryUserToken (interactive). Linger uses
// trusted-LSA S4U first, then an optional named CredMan/LSA URI on the
// linger record only when S4U is insufficient for outbound network creds.
type UserHostConfig struct {
	Admission      UserAdmission
	AdmissionError error // why the policy file could not be loaded, for status
	ProbeUserUnits func(*runtime.UserToken) (bool, error)
	Exe            string
	ExtraArgs      []string
	Daemon         *runtime.DaemonJob
	QueryToken     runtime.TokenSource
	CloseToken     func(*runtime.UserToken) error
	Start          runtime.UserManagerLauncher
	Sessions       runtime.SessionEnumerator
	LingerDir      string
	ListLinger     func() ([]runtime.LingerRecord, error)
	Lookup         runtime.AccountLookup
	LingerToken    runtime.LingerTokenFunc
	Logf           func(string, ...any)
	Now            func() time.Time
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

// UserHost is SID-keyed (one manager per user), not session-keyed.
// First interactive logon starts the manager. Last logoff stops it
// unless the user is lingering.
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
	bySID                map[string]*userInstance
	sessions             map[uint32]string // session ID -> SID
	sessionRequests      map[uint32]uint64
	sessionObservations  map[uint32]userSessionObservation
	nextSessionRequest   uint64
	lastReconcileSession uint32
	nativeWork           map[*userNativeWork]struct{}
	idleDispatch         *userIdleDispatch
}

type userInstance struct {
	id                string
	admissionRevision uint64
	lingerRevision    uint64
	mode              string
	session           uint32
	pid               int
	uncertain         bool
	err               string
	sid               string
	proc              runtime.UserManagerProc
	restartDelay      time.Duration
	nextStart         time.Time
	startedAt         time.Time
	// aliveAt is the last time a liveness check saw proc running. Recovery
	// counts only startedAt..aliveAt as running time, never time after exit.
	aliveAt time.Time
	// A manager is asked to stop once; stopBy is zero when that was not possible.
	stopAsked bool
	stopBy    time.Time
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
		admission:           policy,
		admissionError:      cutText(waitFailMessage(cfg.AdmissionError), maxAdmissionErrorBytes),
		cfg:                 cfg,
		bySID:               make(map[string]*userInstance),
		sessions:            make(map[uint32]string),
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
				h.queueIdleCleanup(h.recordLogoff(sc.SessionID))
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
	tracked := slices.Collect(maps.Keys(h.bySID))
	h.mu.Unlock()
	for _, sid := range tracked {
		h.releaseExited(sid)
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
	requests, sids := h.acceptUserSessions(ids, epoch, revision)
	release()
	h.dispatchReconcileRequests(requests)
	// Query current sessions first: a replacement session for the same SID
	// must be recorded before deciding whether its existing manager is idle.
	for _, sid := range sids {
		h.stopIdleUser(sid)
	}
}

// sessionUserWait limits how long lingering users wait for a session lookup.
const sessionUserWait = 5 * time.Second

// awaitSessionUsers waits until the user of every session that is being looked
// up is known. That user may linger too, and gets the token of the session. A
// lookup that hangs does not hold up the lingering users for longer.
func (h *UserHost) awaitSessionUsers() {
	limit := time.After(sessionUserWait)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		h.mu.Lock()
		unknown := h.sessionUserUnknownLocked()
		h.mu.Unlock()
		if !unknown {
			return
		}
		select {
		case <-tick.C:
		case <-limit:
			return
		case <-h.life.Done():
			return
		}
	}
}

// StartLingering starts user managers for linger records that have no
// session (S4U / named store). Call after Reconcile so logged-on users
// keep a WTS token.
func (h *UserHost) StartLingering() {
	if h == nil || h.store == nil {
		return
	}
	h.awaitSessionUsers()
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
		h.mu.Lock()
		starting := h.startingLocked(rec.SID)
		h.mu.Unlock()
		return starting || h.observeRunning(rec.SID)
	})
	h.dispatchNativeUserWork(len(due), func(i int, work *userNativeWork, done func()) {
		go func() {
			defer done()
			if err := h.startLingerAccepted(due[i], work); err != nil {
				h.cfg.Logf("start lingering user manager %s: %v", due[i].SID, err)
			}
		}()
	})
}

// Logon starts a user manager for the session's SID if none is running.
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
	if inst := h.bySID[h.sessions[sessionID]]; inst != nil && inst.proc == nil && now.Before(inst.nextStart) {
		h.mu.Unlock()
		return
	}
	revision := h.admissionRevision
	policy := h.admission
	work.launching = fmt.Sprintf("user logon of session %d", sessionID)
	h.mu.Unlock()
	origin := userSessionOrigin{session: sessionID, request: request, revision: revision}
	var err error
	tok, err = h.cfg.QueryToken(sessionID)
	if errors.Is(err, runtime.ErrNoSessionUser) {
		h.clearSessionFailure(origin) // as at the sign-in screen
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
	allow, probe := policy.decision(sid)
	if probe {
		allow, err = h.cfg.ProbeUserUnits(tok)
		if err != nil {
			h.recordSessionFailure(origin, sid, "admission-probe", err)
			h.cfg.Logf("user admission probe: %v", err)
			return
		}
	}
	h.clearSessionFailure(origin)
	if !allow {
		return
	}

	accepted, err := h.acceptSessionIdentity(origin, sid, probe, work)
	if err != nil {
		h.cfg.Logf("%v", err)
		return
	}
	if !accepted {
		return
	}

	// From here on the session and the policy decide, not the request: a later
	// event for the same user must not end a start that is still wanted.
	if err := h.ensureRunning(work, tok); err != nil {
		h.cfg.Logf("start user manager %s: %v", sid, err)
		return
	}
	h.cfg.Logf("user manager %s started (session %d)", sid, sessionID)
}

func (h *UserHost) sidFromToken(tok *runtime.UserToken) string {
	if tok == nil {
		return ""
	}
	return tok.Info.SID
}

// Logoff records that a session ended. If that SID has no remaining
// sessions and is not lingering, the user manager is stopped.
func (h *UserHost) Logoff(sessionID uint32) {
	if h == nil {
		return
	}
	sid := h.recordLogoff(sessionID)
	if sid == "" {
		return
	}
	if err := h.stopUser(context.Background(), sid, true); err != nil {
		h.cfg.Logf("stop user manager %s: %v", sid, err)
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

// EnableLinger writes the linger record and starts a user manager if
// none is running (no session required).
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
	if !h.Alive(rec.SID) {
		if err := h.startLinger(rec); err != nil {
			h.cfg.Logf("enable-linger start %s: %v", rec.SID, err)
		}
	}
	return &protocol.LingerResult{SID: rec.SID, User: rec.Name, Lingering: true}, nil
}

// DisableLinger removes the linger record. If no session remains, the
// manager is stopped, and this waits for it. If the user is still logged on,
// the manager stays until last logoff (P1 behavior).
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
	if err := h.stopUser(ctx, rec.SID, true); err != nil {
		return result, protocol.ErrFailed(err.Error())
	}
	return result, nil
}

// Accepted account lookup and record persistence stay visible to shutdown, even
// before a SID is known. Subsequent launch admission separately rechecks closure.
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
	h.releaseExited(rec.SID)
	now := h.cfg.Now()
	h.mu.Lock()
	current, present := h.lingerRecords[rec.SID]
	inst := h.bySID[rec.SID]
	delayed := inst != nil && inst.proc == nil && now.Before(inst.nextStart)
	closed, starting := h.closed, h.startingLocked(rec.SID)
	if !closed && !starting {
		work.sid, work.linger, work.launching = rec.SID, true, "user manager "+rec.SID
	}
	h.mu.Unlock()
	if closed {
		return fmt.Errorf("user host is shutting down or closed")
	}
	if !present || current != rec {
		return fmt.Errorf("linger record is no longer current")
	}
	if delayed {
		return fmt.Errorf("user manager recovery is delayed")
	}
	if starting {
		return fmt.Errorf("another start of this user manager is in progress")
	}
	var err error
	tok, err = h.cfg.LingerToken(rec)
	h.setLaunching(work, "")
	if err != nil {
		h.recordLingerTokenFailure(work, err)
		return err
	}
	if tok != nil {
		if tok.Source != "" {
			h.cfg.Logf("linger token for %s via %s", rec.SID, tok.Source)
		}
	}
	return h.ensureRunning(work, tok)
}

func (h *UserHost) ensureRunning(work *userNativeWork, tok *runtime.UserToken) error {
	sid := work.sid
	stillWanted := func() bool { return h.startWantedLocked(work) } // only under h.mu
	unlock, available := h.ops.tryLock(sid)
	if !available {
		return protocol.ErrBusy()
	}
	defer unlock()
	h.mu.Lock()
	work.gated = true
	h.mu.Unlock()
	inst, err := h.inspectUserLaunch(sid, stillWanted)
	if err != nil {
		return err
	}
	// The SID gate retains this instance while liveness is observed outside h.mu.
	if inst != nil && inst.proc != nil {
		sampled := h.cfg.Now()
		if inst.proc.Alive() {
			h.observeUserAlive(sid, inst, inst.proc, sampled)
			return nil
		}
		if err := h.cleanupUserInstance(context.Background(), sid, inst, true); err != nil {
			return err
		}
	}
	mode, session := userLaunchMode(tok)
	h.setLaunching(work, "user manager "+sid)
	defer h.setLaunching(work, "")
	inst, err = h.acceptUserLaunch(sid, mode, session, stillWanted)
	if err != nil {
		return err
	}
	spec := runtime.UserManagerSpec{
		SID: sid, Token: tok, Exe: h.cfg.Exe,
		ExtraArgs: append([]string(nil), h.cfg.ExtraArgs...), Daemon: h.cfg.Daemon,
		LoadProfile: true,
	}
	proc, err := h.cfg.Start(spec)
	h.setLaunching(work, "")
	superseded := h.applyUserLaunch(sid, inst, proc, err, stillWanted)
	if err != nil {
		return err
	}
	if proc == nil {
		return fmt.Errorf("user manager launcher returned no process")
	}
	if superseded {
		return errors.Join(fmt.Errorf("user manager launch superseded"), h.killUserInstance(context.Background(), sid, inst))
	}
	return nil
}

// stopUser serializes with accepted launches and rechecks the idle policy after
// acquiring the operation lock. A concurrent logon cannot lose its replacement.
func (h *UserHost) stopUser(ctx context.Context, sid string, onlyIdle bool) error {
	unlock, err := h.ops.lockContext(ctx, sid)
	if err != nil {
		return fmt.Errorf("user manager %s: its start or stop in progress did not finish: %w", sid, err)
	}
	defer unlock()
	return h.stopUserLocked(ctx, sid, onlyIdle)
}

// Caller owns the SID gate.
func (h *UserHost) stopUserLocked(ctx context.Context, sid string, onlyIdle bool) error {
	h.mu.Lock()
	inst := h.bySID[sid]
	// A later logon cannot cancel cleanup that already started. Finish the
	// retained obligation before reconciliation may create its replacement.
	if onlyIdle && !h.closed && (inst == nil || !inst.uncertain) {
		if h.mayRunLocked(sid, true) {
			h.mu.Unlock()
			return nil
		}
	}
	h.mu.Unlock()
	return h.killUserInstance(ctx, sid, inst)
}

// Caller owns the per-SID operation lock; failed or pending kills keep the record.
func (h *UserHost) killUserInstance(ctx context.Context, sid string, inst *userInstance) error {
	return h.cleanupUserInstance(ctx, sid, inst, false)
}

func (h *UserHost) cleanupUserInstance(ctx context.Context, sid string, inst *userInstance, retainRecovery bool) error {
	if inst == nil {
		return nil
	}
	if inst.proc == nil {
		h.applyUserCleanup(sid, inst, nil, retainRecovery)
		return nil
	}
	proc := h.acceptUserCleanup(inst)
	err := h.stops.wait(ctx, timers.DefaultClock(), stopKey{user: proc}, h.cfg.StopLimit+userStopSettle, func() error {
		return h.endUserManager(sid, inst, proc)
	})
	if err != nil && ctx.Err() != nil {
		err = fmt.Errorf("the stop of user manager %s has not finished: %w", sid, err)
	}
	h.applyUserCleanup(sid, inst, err, retainRecovery)
	return err
}

// Alive reports whether a manager is running for sid.
func (h *UserHost) Alive(sid string) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	var proc runtime.UserManagerProc
	if inst := h.bySID[sid]; inst != nil {
		proc = inst.proc
	}
	h.mu.Unlock()
	return proc != nil && proc.Alive()
}

// observeRunning is Alive that also records the observation for recovery.
func (h *UserHost) observeRunning(sid string) bool {
	h.mu.Lock()
	inst := h.bySID[sid]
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
	h.observeUserAlive(sid, inst, proc, sampled)
	return true
}

// Running returns SIDs with a live manager.
func (h *UserHost) Running() []string {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	procs := make(map[string]runtime.UserManagerProc, len(h.bySID))
	for sid, inst := range h.bySID {
		if inst != nil && inst.proc != nil {
			procs[sid] = inst.proc
		}
	}
	h.mu.Unlock()
	out := make([]string, 0, len(procs))
	for sid, proc := range procs {
		if proc.Alive() {
			out = append(out, sid)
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
	return len(h.bySID)
}

func (h *UserHost) String() string {
	if h == nil {
		return "userhost<nil>"
	}
	return fmt.Sprintf("userhost managers=%d lingering=%d", h.ManagerCount(), h.LingerCount())
}
