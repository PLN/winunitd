package manager

import (
	"context"
	"errors"
	"fmt"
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

type userNativeWork struct {
	done  chan struct{}
	class userWorkClass
	// sid is the user this work starts a manager for, once that is accepted;
	// probed is whether this admission found unit files. A withdrawn start lost
	// the session or the linger grant it was accepted for. All under h.mu.
	sid               string
	probed, withdrawn bool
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

// Admission is closed before this snapshot. Unknown-SID lookups cannot escape
// shutdown merely because they have not published a user-manager instance yet.
func (h *UserHost) drainNativeUserWork(ctx context.Context) error {
	return h.cleanupNativeUserWork(ctx, true)
}

// Reconciliation retries completed failures without waiting for live lookups.
// Both paths join the same close attempt, including after a caller times out.
func (h *UserHost) cleanupNativeUserWork(ctx context.Context, drain bool) error {
	h.mu.Lock()
	work := make([]*userNativeWork, 0, len(h.nativeWork))
	for w := range h.nativeWork {
		work = append(work, w)
	}
	h.mu.Unlock()
	var result error
	for _, w := range work {
		if !drain {
			select {
			case <-w.done:
			default:
				continue
			}
		}
		select {
		case <-w.done:
		case <-ctx.Done():
			return errors.Join(result, ctx.Err())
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
