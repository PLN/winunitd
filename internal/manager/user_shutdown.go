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

// One retained pass owns this bounded worker group. A blocked gate does not
// delay every other manager's stop, and retries join rather than duplicate workers.
func (h *UserHost) shutdownPass(ctx context.Context) error {
	managers := h.acceptUserShutdown()
	// Ask all before waiting for any: they share one moment, however many there
	// are. One whose launch still has to return is terminated then.
	keys := make([]userKey, 0, len(managers))
	for key, inst := range managers {
		h.askUserManager(inst)
		keys = append(keys, key)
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
	for i := 0; i < userShutdownWorkers && i < len(keys); i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				mu.Lock()
				if next == len(keys) || ctx.Err() != nil {
					mu.Unlock()
					return
				}
				key := keys[next]
				next++
				mu.Unlock()
				record(h.stopUserForShutdown(ctx, grace, key))
			}
		}()
	}
	// Token work without an account and close retries get their own progress path.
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
func (h *UserHost) stopUserForShutdown(ctx, grace context.Context, key userKey) error {
	unlock, free := h.ops.tryLock(key.String()) // with many users, grace can be over already
	if !free {
		var err error
		if unlock, err = h.ops.lockContext(grace, key.String()); err != nil {
			if left := h.launchLeftBehind(key); left != nil && ctx.Err() == nil {
				return left
			}
			return h.stopUser(ctx, key, false)
		}
	}
	defer unlock()
	return h.stopUserLocked(ctx, key, false)
}

// launchLeftBehind is the error for a creation that Windows has not returned from
// and that holds the manager's gate. A logon that hangs does not.
func (h *UserHost) launchLeftBehind(key userKey) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for w := range h.nativeWork {
		if w.start != nil && w.start.key == key && w.gated && w.launching != "" {
			return fmt.Errorf("%s: %w", w.launching, ErrLaunchPending)
		}
	}
	return nil
}
