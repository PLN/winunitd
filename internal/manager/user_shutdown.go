package manager

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
)

const userShutdownWorkers = 4

// One retained pass owns this bounded worker group. A blocked SID gate does not
// delay every other user's stop, and retries join rather than duplicate workers.
func (h *UserHost) shutdownPass(ctx context.Context) error {
	managers := h.acceptUserShutdown()
	// Ask all before waiting for any: they share one moment, however many there
	// are. One whose launch still has to return is terminated then.
	sids := make([]string, 0, len(managers))
	for sid, inst := range managers {
		h.askUserManager(sid, inst)
		sids = append(sids, sid)
	}
	h.mu.Lock()
	dispatch := h.idleDispatch
	h.mu.Unlock()
	var mu sync.Mutex
	failed := make(map[string]error) // one line each, also when seen twice
	record := func(err error) {
		if err != nil {
			mu.Lock()
			failed[err.Error()] = err
			mu.Unlock()
		}
	}
	grace, cancel := context.WithTimeout(ctx, closeLaunchGrace)
	defer cancel()
	var next int
	var workers sync.WaitGroup
	for i := 0; i < userShutdownWorkers && i < len(sids); i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				mu.Lock()
				if next == len(sids) || ctx.Err() != nil {
					mu.Unlock()
					return
				}
				sid := sids[next]
				next++
				mu.Unlock()
				record(h.stopUserForShutdown(ctx, grace, sid))
			}
		}()
	}
	// Unknown-SID token work and close retries get their own progress path.
	h.drainNativeUserWork(ctx, grace, record)
	workers.Wait()
	if dispatch != nil {
		select {
		case <-dispatch.done:
		case <-ctx.Done():
			record(ctx.Err())
		}
	}
	var result []error
	for _, line := range slices.Sorted(maps.Keys(failed)) {
		result = append(result, failed[line])
	}
	return errors.Join(append(result, ctx.Err())...)
}

// stopUserForShutdown stops one user manager, but does not wait longer than
// grace for a launch that Windows does not return from. A manager that is
// already stopping holds the same gate and is waited for.
func (h *UserHost) stopUserForShutdown(ctx, grace context.Context, sid string) error {
	unlock, free := h.ops.tryLock(sid) // with many users, grace can be over already
	if !free {
		var err error
		if unlock, err = h.ops.lockContext(grace, sid); err != nil {
			if left := h.launchLeftBehind(sid); left != nil && ctx.Err() == nil {
				return left
			}
			return h.stopUser(ctx, sid, false)
		}
	}
	defer unlock()
	return h.stopUserLocked(ctx, sid, false)
}

// launchLeftBehind is the error for a creation that Windows has not returned from
// and that holds the SID gate. A logon that hangs does not: that user can have a
// manager from a session.
func (h *UserHost) launchLeftBehind(sid string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for w := range h.nativeWork {
		if w.sid == sid && w.gated && w.launching != "" {
			return fmt.Errorf("%s: %w", w.launching, ErrLaunchPending)
		}
	}
	return nil
}
