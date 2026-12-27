package manager

import (
	"context"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
)

const userIdleCleanupWorkers = 4

// maxUserManagers is an account's manager for every level.
const maxUserManagers = 3 * maxTrackedUserAccounts

// Pruning at admission leaves at most the tracked-owner limit plus one entry
// per active worker finishing after another cleanup removed that owner.
const maxUserIdleRequests = maxUserManagers + userIdleCleanupWorkers

type userIdleRequest struct {
	revision uint64
	active   bool
	due      time.Time
}

type userIdleDispatch struct {
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	wake    chan struct{}
	pending map[userKey]*userIdleRequest // guarded by h.mu; only retained managers
	active  int
}

// The notification listener records logoff before requesting cleanup. One
// retained dispatcher owns a bounded worker group; busy gates consume no
// workers, and repeated notifications coalesce into the manager's entry.
func (h *UserHost) queueIdleCleanup(key userKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.queueIdleCleanupLocked(key)
}

// queueAccountCleanup is queueIdleCleanup for each manager of an account.
func (h *UserHost) queueAccountCleanup(sid string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.queueAccountCleanupLocked(sid)
}

func (h *UserHost) queueAccountCleanupLocked(sid string) {
	for _, level := range protocol.Levels {
		h.queueIdleCleanupLocked(userKey{sid, level})
	}
}

func (h *UserHost) queueIdleCleanupLocked(key userKey) {
	if h.closed || h.managers[key] == nil {
		return
	}
	d := h.idleDispatch
	if d == nil {
		ctx, cancel := context.WithCancel(context.Background())
		d = &userIdleDispatch{ctx: ctx, cancel: cancel, done: make(chan struct{}), wake: make(chan struct{}, 1), pending: make(map[userKey]*userIdleRequest)}
		h.idleDispatch = d
		go h.runIdleCleanup(d)
	}
	r := d.pending[key]
	if r == nil {
		if len(d.pending) >= maxUserManagers {
			for queued, pending := range d.pending {
				if !pending.active && h.managers[queued] == nil {
					delete(d.pending, queued)
				}
			}
		}
		r = &userIdleRequest{}
		d.pending[key] = r
	}
	r.revision++
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// stopIdleUser stops a manager for a periodic pass if nothing holds it any
// more. A start in progress, or a stop that takes longer than a moment,
// is left to the idle cleanup: one user must not hold up the pass. While the
// user of a session is still being looked up, that may be this one with another
// session; then only a failed cleanup of a manager in a session is retried.
func (h *UserHost) stopIdleUser(key userKey) {
	h.mu.Lock()
	inst := h.managers[key]
	undecided := key.level != protocol.LevelBackground && h.sessionUserUnknownLocked() && inst != nil && !inst.uncertain
	h.mu.Unlock()
	if undecided {
		return
	}
	ctx, cancel := context.WithTimeout(h.life, time.Second)
	defer cancel()
	unlock, free := h.ops.tryLock(key.String())
	if !free {
		h.queueIdleCleanup(key)
		return
	}
	err := h.stopUserLocked(ctx, key, true)
	unlock()
	if ctx.Err() != nil {
		h.queueIdleCleanup(key)
	} else if err != nil {
		h.cfg.Logf("reconcile user manager %s: %v", key, err)
	}
}

func (h *UserHost) runIdleCleanup(d *userIdleDispatch) {
	defer close(d.done)
	defer d.cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		h.mu.Lock()
		if d.active == 0 && (h.closed || len(d.pending) == 0) {
			if h.idleDispatch == d {
				h.idleDispatch = nil
			}
			h.mu.Unlock()
			return
		}
		var candidates []userKey
		if !h.closed && d.active < userIdleCleanupWorkers {
			for key, r := range d.pending {
				if !r.active && !time.Now().Before(r.due) {
					candidates = append(candidates, key)
				}
			}
		}
		h.mu.Unlock()
		for _, key := range candidates {
			unlock, ok := h.ops.tryLock(key.String())
			if !ok {
				continue
			}
			h.mu.Lock()
			r := d.pending[key]
			if h.closed || d.active == userIdleCleanupWorkers || r == nil || r.active {
				h.mu.Unlock()
				unlock()
				continue
			}
			r.active = true
			revision := r.revision
			d.active++
			h.mu.Unlock()
			go func(key userKey, r *userIdleRequest, revision uint64, unlock func()) {
				// The stop remains owned by stopSet and managers, with its whole
				// limit, if this worker's wait expires. Independent users then
				// get capacity.
				ctx, cancel := context.WithTimeout(d.ctx, time.Second)
				err := h.stopUserLocked(ctx, key, true)
				cancel()
				unlock()
				h.mu.Lock()
				d.active--
				r.active = false
				if (err == nil && r.revision == revision) || h.managers[key] == nil {
					delete(d.pending, key)
				} else {
					r.due = time.Now().Add(time.Second)
				}
				h.mu.Unlock()
				select {
				case d.wake <- struct{}{}:
				default:
				}
			}(key, r, revision, unlock)
		}
		select {
		case <-d.wake:
		case <-tick.C:
		}
	}
}
