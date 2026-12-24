package manager

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/unit"
)

// watchIO is the shared registry / eventlog / path watch surface.
type watchIO interface {
	C() <-chan struct{}
	Close() error
}

// watchRuntime is the armed-hub state for one unit. Registry, eventlog,
// and path all store this on unitRuntime.hub so close/fail/disarm/sync
// share one path (issue #67).
type watchRuntime struct {
	gen             uint64
	unit            *unit.Unit // immutable definition captured when the watches were opened
	revision        string
	closeMu         sync.Mutex
	cancel          context.CancelFunc
	watches         []watchIO
	existsSatisfied bool
	reloadClosing   bool // guarded by manager.mu; one retained reload cleanup worker
}

func (h *watchRuntime) stop() error {
	if h == nil {
		return nil
	}
	h.closeMu.Lock()
	defer h.closeMu.Unlock()
	if h.cancel != nil {
		h.cancel()
	}
	if err := closeWatchers(h.watches); err != nil {
		return err
	}
	h.watches = nil
	return nil
}

func closeWatchers(ws []watchIO) error {
	var wg sync.WaitGroup
	errs := make(chan error, len(ws))
	for _, w := range ws {
		if w == nil {
			continue
		}
		wg.Add(1)
		go func(w watchIO) {
			defer wg.Done()
			errs <- w.Close()
		}(w)
	}
	wg.Wait()
	close(errs)
	var result error
	for err := range errs {
		result = errors.Join(result, err)
	}
	return result
}

func toWatchIO[W watchIO](ws []W) []watchIO {
	out := make([]watchIO, len(ws))
	for i, w := range ws {
		out[i] = w
	}
	return out
}

func (m *Manager) installHub(u *unit.Unit, revision string, opened []watchIO, cancel context.CancelFunc, existsSatisfied bool) (*watchRuntime, error) {
	h := &watchRuntime{unit: u, revision: revision, cancel: cancel, watches: opened, existsSatisfied: existsSatisfied}
	if err := m.acceptHub(h); err != nil {
		return nil, errors.Join(err, m.disposeHub(u.Name, h))
	}
	return h, nil
}

func (m *Manager) runWatch(ctx context.Context, name, failMsg string, h *watchRuntime, w watchIO, onFire func(string, *watchRuntime)) {
	if w == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-w.C():
			if !ok {
				select {
				case <-ctx.Done():
					return
				default:
					m.failHub(name, h, fmt.Errorf("%s: %s", core.ReasonConfiguration, failMsg))
				}
				return
			}
			onFire(name, h)
		}
	}
}

func (m *Manager) failHub(name string, h *watchRuntime, err error) {
	if m.acceptHubFailure(hubCleanup{name: name, hub: h, err: err}) {
		_ = m.closeHub(context.Background(), name, h, defaultStopTimeout)
	}
}

func (m *Manager) disarmHub(name string) error {
	return m.disarmHubContext(context.Background(), name, defaultStopTimeout)
}

func (m *Manager) disarmHubContext(ctx context.Context, name string, timeout time.Duration) error {
	if m == nil {
		return nil
	}
	h := m.acceptHubDisarm(name)
	return m.closeHub(ctx, name, h, timeout)
}

func (m *Manager) closeHub(ctx context.Context, name string, h *watchRuntime, timeout time.Duration) error {
	if h == nil {
		return nil
	}
	if h.cancel != nil {
		h.cancel()
	}
	err := m.stops.wait(ctx, m.clock(), stopKey{hub: h}, timeout, h.stop)
	m.applyHubCleanup(hubCleanup{name: name, hub: h, err: err})
	return err
}

// disposeHub keeps partial opens on their unit for stop retry when possible.
// Rejected groups without a unit owner remain in manager close ownership.
func (m *Manager) disposeHub(name string, h *watchRuntime) error {
	if m.retainHubDisposal(name, h) {
		return m.closeHub(context.Background(), name, h, defaultStopTimeout)
	}
	if h.cancel != nil {
		h.cancel()
	}
	err := m.stops.wait(context.Background(), m.clock(), stopKey{hub: h}, defaultStopTimeout, h.stop)
	m.applyPendingHubCleanup(h, err)
	return err
}

func (m *Manager) syncHubsLocked() {
	stale := m.reconcileHubsLocked()
	if len(stale) == 0 {
		return
	}
	go func() {
		for _, h := range stale {
			_ = m.closeHub(context.Background(), h.name, h.hub, defaultStopTimeout)
			m.finishReloadHubCleanup(h.hub)
		}
	}()
}

// startHubCompanion starts the counterpart unit. A still-running
// Type=simple early-returns in launch admission without bumping gen (C1);
// Start is serialized per unit (C3).
func (m *Manager) startHubCompanion(name string, h *watchRuntime, companion func(*unit.Unit) string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.stateOfLocked(name) != core.Active {
		m.mu.Unlock()
		return
	}
	rt := m.units[name]
	if rt == nil || h == nil || rt.hub != h || rt.stopping || rt.cleanupPending() || rt.unavailable || m.closed {
		m.mu.Unlock()
		return
	}
	activated := companion(h.unit)
	m.mu.Unlock()
	if activated == "" {
		return
	}
	m.startFromWatch(context.Background(), activated, &watchOrigin{name: name, hub: h})
}

// watchOrigin binds queued activation to the exact armed watch generation.
// Validate at admission and again after the destination operation gate opens.
type watchOrigin struct {
	name string
	hub  *watchRuntime
}

func (*watchOrigin) countsStartLimit() bool { return true }

func (o *watchOrigin) validLocked(m *Manager) bool {
	rt := m.units[o.name]
	return !m.closed && rt != nil && o.hub != nil && rt.hub == o.hub && rt.gen == o.hub.gen && !rt.stopping && !rt.unavailable && !rt.cleanupPending()
}
