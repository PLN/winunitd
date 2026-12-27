package userlevel

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"slices"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
)

// probeTimeout bounds the question to an endpoint whose answer only tells an
// older service from an absent one.
const probeTimeout = 3 * time.Second

// serviceQuery asks Windows whether the winunitd service runs as process pid.
// A state file cannot show that the service that wrote it is still there.
type serviceQuery interface {
	Running(pid int) (bool, error)
}

// locator finds the managers of an account's levels.
type locator struct {
	stateDir   func() (string, error)
	service    serviceQuery
	dialPipe   func(ctx context.Context, name string) (net.Conn, error)
	verify     func(conn net.Conn, sid string, level protocol.Level, recorded func() (bool, error)) error
	dialSystem func(ctx context.Context) (net.Conn, error)
	dialUser   func(ctx context.Context, sid string) (net.Conn, error)
}

var installed = &locator{
	stateDir:   defaultDir,
	service:    windowsService{},
	dialPipe:   protocol.DialPipe,
	verify:     protocol.VerifyUserLevelServer,
	dialSystem: protocol.DialDefault,
	dialUser:   protocol.DialUser,
}

// Dial connects to the manager of one level of the account sid. It never
// connects to another level. Its error is a *LevelError, or os.ErrInvalid for a
// bad SID or level, before anything is dialled.
func Dial(ctx context.Context, sid string, level protocol.Level) (net.Conn, error) {
	return installed.dial(ctx, sid, level)
}

// States returns the state of every level of the account sid, in the order of
// protocol.Levels.
func States(ctx context.Context, sid string) ([]LevelState, error) {
	return installed.states(ctx, sid)
}

func checkSID(sid string) error {
	if !validSID(sid) {
		return fmt.Errorf("%w: SID %q", os.ErrInvalid, sid)
	}
	return nil
}

func checkLevel(level protocol.Level) error {
	if _, err := protocol.ParseLevel(string(level)); err != nil {
		return fmt.Errorf("%w: %w", os.ErrInvalid, err)
	}
	return nil
}

func (l *locator) dial(ctx context.Context, sid string, level protocol.Level) (net.Conn, error) {
	if err := checkSID(sid); err != nil {
		return nil, err
	}
	if err := checkLevel(level); err != nil {
		return nil, err
	}
	conn, err := l.connect(ctx, sid, level)
	if err == nil {
		return conn, nil
	}
	var outcome *LevelError
	if errors.As(err, &outcome) {
		return nil, outcome
	}
	return nil, l.explain(ctx, sid, level, err)
}

// connect returns a connection to the manager that serves the level. Its error
// is a *LevelError when it already is the outcome, else the reason why no such
// manager answers.
func (l *locator) connect(ctx context.Context, sid string, level protocol.Level) (_ net.Conn, resultErr error) {
	conn, err := l.dialPipe(ctx, protocol.UserLevelPipeName(sid, level))
	if errors.Is(err, fs.ErrPermission) {
		return nil, outcome(LevelState{Level: level}, ErrCallerNotAllowed, err)
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			_ = conn.Close()
		}
	}()
	if err := l.verify(conn, sid, level, func() (bool, error) { return l.recordedRights(ctx, sid, level) }); err != nil {
		return nil, err
	}
	capabilities, err := askCapabilities(ctx, conn)
	var refusal *protocol.Error
	if errors.As(err, &refusal) && refusal.Code == protocol.CodePermissionDenied {
		return nil, outcome(LevelState{Level: level}, ErrCallerNotAllowed, err)
	}
	if err != nil {
		return nil, fmt.Errorf("the manager on the level's pipe does not identify itself: %w", err)
	}
	if !knowsLevels(capabilities) || capabilities.Level != level {
		return nil, fmt.Errorf("the manager on the level's pipe says it serves level %q", capabilities.Level)
	}
	return conn, nil
}

func (l *locator) recordedRights(ctx context.Context, sid string, level protocol.Level) (bool, error) {
	states, err := l.states(ctx, sid)
	if err != nil {
		return false, &LevelError{LevelState{Level: level}, err}
	}
	state := pick(states, level)
	if state.FullRights == nil {
		return false, outcome(state, ErrAvailabilityUnknown, errors.New("the service has not recorded the rights of the manager"))
	}
	return *state.FullRights, nil
}

// explain says why no manager of the level answered: cause.
func (l *locator) explain(ctx context.Context, sid string, level protocol.Level, cause error) *LevelError {
	states, err := l.states(ctx, sid)
	if err != nil {
		if !errors.Is(cause, fs.ErrNotExist) {
			err = fmt.Errorf("%w; %w", err, cause)
		}
		return &LevelError{LevelState{Level: level}, err}
	}
	state := pick(states, level)
	var kind error
	switch state.State {
	case protocol.LevelStateNotSignedIn:
		kind = ErrNotSignedIn
	case protocol.LevelStateNotAllowed:
		kind = ErrLevelNotAllowed
	case protocol.LevelStateUnavailable:
		kind = ErrNoSuchLevel
	case protocol.LevelStateStarting, protocol.LevelStateStopping, protocol.LevelStateWaiting:
		kind = ErrLevelNotRunning
	default: // running, by the service's record
		return outcome(state, ErrAvailabilityUnknown, fmt.Errorf("its pipe does not answer: %w", cause))
	}
	if errors.Is(cause, fs.ErrNotExist) {
		cause = nil // an absent pipe is what these states mean
	}
	return outcome(state, kind, cause)
}

func outcome(state LevelState, kind, cause error) *LevelError {
	if cause != nil {
		kind = fmt.Errorf("%w: %w", kind, cause)
	}
	return &LevelError{state, kind}
}

func pick(states []LevelState, level protocol.Level) LevelState {
	return states[slices.IndexFunc(states, func(s LevelState) bool { return s.Level == level })]
}

// states reads what the running service recorded. Nothing in a file counts
// before Windows confirms that the service that wrote it still runs.
//
// service.json is read before the account's file, and Windows asked after
// both: a service that restarts in between shows in its process ID.
func (l *locator) states(ctx context.Context, sid string) ([]LevelState, error) {
	if err := checkSID(sid); err != nil {
		return nil, err
	}
	dir, err := l.stateDir()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAvailabilityUnknown, err)
	}
	service, serviceErr := readService(dir)
	account, accountErr := readAccount(dir, sid)
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAvailabilityUnknown, err)
	}
	if errors.Is(accountErr, fs.ErrPermission) {
		return nil, fmt.Errorf("%w: %w", ErrCallerNotAllowed, accountErr)
	}
	if serviceErr != nil {
		return nil, l.withoutRecord(ctx, sid, serviceErr)
	}
	running, err := l.service.Running(service.PID)
	if err != nil {
		return nil, l.withoutRecord(ctx, sid, err)
	}
	if !running {
		return nil, l.withoutRecord(ctx, sid, fmt.Errorf("the winunitd service does not run as process %d, which wrote the state files", service.PID))
	}
	if accountErr != nil && !errors.Is(accountErr, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %w", ErrAvailabilityUnknown, accountErr)
	}
	states := make([]LevelState, 0, len(protocol.Levels))
	for _, level := range protocol.Levels {
		switch {
		case account != nil:
			states = append(states, StateOf(level, account.Levels[level]))
		case level == protocol.LevelSession && service.SessionAdmission == protocol.SessionAdmissionUnitFiles:
			states = append(states, LevelState{Level: level, State: protocol.LevelStateNotSignedIn, Code: protocol.LevelCodeNoSession,
				Reason: "the service has not seen this account sign in"})
		default:
			states = append(states, LevelState{Level: level, State: protocol.LevelStateNotAllowed, Code: protocol.LevelCodeNoGrant,
				Reason: "nothing grants this account a level"})
		}
	}
	return states, nil
}

// withoutRecord is for a service with no record that counts, for the reason
// missing: none, or one that a newer version left behind. It tells a service
// that is older than levels from one that is not there. The system endpoint admits administrators only; the account's own
// manager answers the account too.
func (l *locator) withoutRecord(ctx context.Context, sid string, missing error) error {
	reasons := fmt.Errorf("%w: %w", ErrAvailabilityUnknown, missing)
	for _, dial := range []func(context.Context) (net.Conn, error){
		l.dialSystem,
		func(ctx context.Context) (net.Conn, error) { return l.dialUser(ctx, sid) },
	} {
		older, err := isOlder(ctx, dial)
		if err != nil {
			reasons = fmt.Errorf("%w; %w", reasons, err)
			continue
		}
		if older {
			return ErrLevelsUnsupported
		}
		// Final, also where the other one would say something else: what serves
		// the account's pipe must not talk a caller out of the service's levels.
		return fmt.Errorf("%w: winunitd knows levels but has no record of them that counts: %w", ErrAvailabilityUnknown, missing)
	}
	return reasons
}

// isOlder reports whether the manager that answers predates levels. An error
// means that none answered.
func isOlder(ctx context.Context, dial func(context.Context) (net.Conn, error)) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	conn, err := dial(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	capabilities, err := askCapabilities(ctx, conn)
	var refusal *protocol.Error
	if errors.As(err, &refusal) && refusal.Code == protocol.CodeMethodNotFound {
		return true, nil // older than the question itself
	}
	if err != nil {
		return false, err
	}
	return !knowsLevels(capabilities), nil
}

func knowsLevels(capabilities *protocol.CapabilitiesResult) bool {
	return slices.Contains(capabilities.Features, protocol.FeatureUserLevels)
}

// askCapabilities asks the manager on conn who it is, bounded by ctx. After an
// error that is not the manager's own reply, conn is of no more use.
func askCapabilities(ctx context.Context, conn net.Conn) (*protocol.CapabilitiesResult, error) {
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	capabilities, err := protocol.NewClient(conn).Capabilities(ctx)
	if !stop() {
		return nil, ctx.Err()
	}
	return capabilities, err
}
