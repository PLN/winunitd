package manager

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/timers"
)

// Failed token cleanup retains its slot. There can never be more pending native
// logon/linger operations than this limit, including work before the SID is known.
const maxNativeUserWork = 4

// Four admissions plus one each for reconciliation, policy, linger scan and
// explicit revocation. Ordinary admissions cannot consume completion capacity.
const maxNativeUserWorkTotal = maxNativeUserWork + 4

type userWorkClass uint8

const (
	userWorkAdmission userWorkClass = iota
	userWorkReconcile
	userWorkPolicy
	userWorkLingerScan
	userWorkRevocation
)

func (c userWorkClass) String() string {
	return [...]string{"user logon", "session enumeration", "user admission policy", "linger scan", "linger change"}[c]
}

type userNativeWork struct {
	done  chan struct{}
	class userWorkClass
	// sid is the user this work starts a manager for, once that is accepted;
	// probed is whether this admission found unit files. A withdrawn start lost
	// the session or the linger grant it was accepted for; linger is whether it
	// logs on with that grant. All under h.mu.
	sid                       string
	probed, linger, withdrawn bool
	// launching names the logon or process creation that Windows has not
	// returned from, empty when there is none; gated is whether this work holds
	// the SID gate meanwhile. Under h.mu.
	launching string
	gated     bool
	// token is set under h.mu only after the worker's first close fails.
	token *runtime.UserToken
}

func (h *UserHost) acceptNativeUserWork() (*userNativeWork, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.acceptNativeUserWorkLocked()
}

func (h *UserHost) acceptNativeUserWorkLocked() (*userNativeWork, error) {
	return h.acceptUserWorkClassLocked(userWorkAdmission)
}

// startingLocked reports whether a start for sid is in flight. One that only
// still has to close its token is over. Caller holds h.mu.
func (h *UserHost) startingLocked(sid string) bool {
	for w := range h.nativeWork {
		if sid != "" && w.sid == sid && w.token == nil {
			return true
		}
	}
	return false
}

// dispatchNativeUserWork starts count workers, as many at a time as there are
// free places, and waits for them; a place that comes free is used at once. It
// returns how many it started: without a place and without a worker of its own
// to wait for, the rest is left to a later pass. start must not block and calls
// done at the end of its worker.
func (h *UserHost) dispatchNativeUserWork(count int, start func(i int, work *userNativeWork, done func())) int {
	ended := make(chan struct{}, maxNativeUserWork)
	next, active := 0, 0
	for next < count || active > 0 {
		for next < count && active < maxNativeUserWork {
			work, err := h.acceptNativeUserWork()
			if err != nil {
				break
			}
			start(next, work, func() { ended <- struct{}{} })
			next++
			active++
		}
		if active == 0 {
			break
		}
		var retry <-chan time.Time // somebody else's worker may free a place
		if next < count {
			retry = time.After(100 * time.Millisecond)
		}
		select {
		case <-ended:
			active--
		case <-retry:
		case <-h.life.Done(): // the shutdown waits for the work itself
			return next
		}
	}
	return next
}

func (h *UserHost) acceptUserWorkClass(class userWorkClass) (*userNativeWork, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.acceptUserWorkClassLocked(class)
}

func (h *UserHost) acceptUserWorkClassLocked(class userWorkClass) (*userNativeWork, error) {
	if h.closed {
		return nil, fmt.Errorf("user host is shutting down or closed")
	}
	if h.cfg.AdmissionHold != "" && (class == userWorkAdmission || class == userWorkReconcile || class == userWorkLingerScan) {
		return nil, fmt.Errorf("user-manager admission is held: %s", h.cfg.AdmissionHold)
	}
	limit := 1
	if class == userWorkAdmission {
		limit = maxNativeUserWork
	}
	count := 0
	for w := range h.nativeWork {
		if w.class == class {
			count++
		}
	}
	if count >= limit {
		return nil, protocol.ErrBusy()
	}
	if h.nativeWork == nil {
		h.nativeWork = make(map[*userNativeWork]struct{})
	}
	w := &userNativeWork{done: make(chan struct{}), class: class}
	h.nativeWork[w] = struct{}{}
	return w, nil
}

func (h *UserHost) finishNativeUserWork(w *userNativeWork, token *runtime.UserToken) error {
	var err error
	if token != nil {
		err = h.cfg.CloseToken(token)
	}
	h.mu.Lock()
	if err == nil {
		delete(h.nativeWork, w)
	} else {
		w.token = token
	}
	close(w.done)
	h.mu.Unlock()
	return err
}

func (h *UserHost) setLaunching(w *userNativeWork, what string) {
	h.mu.Lock()
	w.launching = what
	h.mu.Unlock()
}

// leftBehind is the error for work that is still inside Windows, or nil. A
// logon or creation that returns after the seal starts nothing any more, but it
// may already have made a process: the daemon job then has to stay open.
func (h *UserHost) leftBehind(w *userNativeWork) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	select {
	case <-w.done: // at the last moment
		return nil
	default:
	}
	switch {
	case w.launching != "":
		return fmt.Errorf("%s: %w", w.launching, ErrLaunchPending)
	case w.sid != "":
		return nil // it is ending what it started
	case w.class == userWorkAdmission: // neither a logon nor a start
		return errors.New("linger change did not return")
	default:
		return errors.New(w.class.String() + " did not return")
	}
}

// drainNativeUserWork waits for all work accepted before the seal, also for a
// lookup whose user is not known yet. It does not wait longer than grace for a
// call that Windows does not return from, and reports it.
func (h *UserHost) drainNativeUserWork(ctx, grace context.Context, record func(error)) {
	h.mu.Lock()
	work := slices.Collect(maps.Keys(h.nativeWork))
	h.mu.Unlock()
	for _, w := range work {
		select {
		case <-w.done:
			continue
		case <-grace.Done():
		}
		if ctx.Err() == nil {
			if err := h.leftBehind(w); err != nil {
				record(err)
				continue
			}
		}
		select {
		case <-w.done:
		case <-ctx.Done():
			record(ctx.Err())
			return
		}
	}
	record(h.cleanupNativeUserWork(ctx))
}

// cleanupNativeUserWork retries tokens that failed to close, without waiting
// for live lookups. Callers join the same close attempt, including after one
// times out.
func (h *UserHost) cleanupNativeUserWork(ctx context.Context) error {
	h.mu.Lock()
	work := make([]*userNativeWork, 0, len(h.nativeWork))
	for w := range h.nativeWork {
		work = append(work, w)
	}
	h.mu.Unlock()
	var result error
	for _, w := range work {
		select {
		case <-w.done:
		default:
			continue
		}
		err := h.stops.wait(ctx, timers.DefaultClock(), stopKey{userWork: w}, 0, func() error {
			h.mu.Lock()
			_, retained := h.nativeWork[w]
			token := w.token
			h.mu.Unlock()
			if !retained || token == nil {
				return nil
			}
			if err := h.cfg.CloseToken(token); err != nil {
				return fmt.Errorf("retained user token cleanup: %w", err)
			}
			h.mu.Lock()
			delete(h.nativeWork, w)
			h.mu.Unlock()
			return nil
		})
		result = errors.Join(result, err)
	}
	return result
}

// NativeWorkCount includes active lookups/launches and retained token cleanup.
func (h *UserHost) NativeWorkCount() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.nativeWork)
}
