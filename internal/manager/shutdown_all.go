package manager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/PLN/winunitd/internal/timers"
)

// shutdownPhases keeps what each half of a pass is doing and the errors it has
// returned so far, so that a deadline can say what did not finish without
// losing what already failed.
type shutdownPhases struct {
	mu            sync.Mutex
	system, users string // empty once done
	failed        error
}

// next records err and moves half to its next phase. An expired ctx ended the
// step early, so its phase stays.
func (p *shutdownPhases) next(ctx context.Context, half *string, name string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	*half = name
	p.failed = errors.Join(p.failed, err)
}

// expired describes a pass that ctx ended, or is nil when nothing was pending.
// What did not finish comes first: a reader may keep only the first lines.
func (p *shutdownPhases) expired(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var names []string
	for _, name := range []string{p.system, p.users} {
		if name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	return errors.Join(fmt.Errorf("%s did not finish: %w", strings.Join(names, " and "), ctx.Err()), p.failed)
}

// ShutdownAll seals both admission domains before either begins teardown. System
// and user cleanup share one caller deadline and progress independently. Success
// includes manager-owned controls and journal closure; the caller still owns the
// control listener and broker job. Admission stays closed until process restart.
func ShutdownAll(ctx context.Context, units *Manager, users *UserHost) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var stops *stopSet
	if units != nil {
		stops = &units.stops
	} else if users != nil {
		stops = &users.stops
	} else {
		return ctx.Err()
	}
	for {
		var ownsPass atomic.Bool
		err := stops.wait(ctx, timers.DefaultClock(), stopKey{allSystem: units, allUsers: users}, 0, func() error {
			ownsPass.Store(true)
			phases := &shutdownPhases{system: "closing admission"}
			stops.mu.Lock()
			stops.phases = phases
			stops.mu.Unlock()
			return shutdownAllPass(ctx, units, users, phases)
		})
		if ctx.Err() == nil && !ownsPass.Load() && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			continue
		}
		if ctx.Err() != nil {
			// Also a caller that joined a pass, such as one of maintenance.
			stops.mu.Lock()
			phases := stops.phases
			stops.mu.Unlock()
			if late := phases.expired(ctx); late != nil {
				return late
			}
		}
		return errors.Join(err, ctx.Err())
	}
}

// The outer retained pass bounds caller waits. Join both workers here even
// after deadline, so a slow decision lock cannot multiply workers on retries.
func shutdownAllPass(ctx context.Context, units *Manager, users *UserHost, phases *shutdownPhases) error {
	// This is the only combined lock order: manager, then user host. Holding
	// both publishes one barrier before workers can observe either domain.
	if units != nil {
		units.mu.Lock()
	}
	if users != nil {
		users.mu.Lock()
	}
	if units != nil {
		units.sealShutdownLocked()
	}
	if users != nil {
		users.sealShutdownLocked()
		users.mu.Unlock()
	}
	if units != nil {
		units.mu.Unlock()
	}
	results := make(chan error, 2)
	phases.next(ctx, &phases.system, "stopping units", nil)
	phases.next(ctx, &phases.users, "stopping user managers", nil)
	go func() {
		stopErr := units.Shutdown(ctx)
		phases.next(ctx, &phases.system, "closing the system manager", stopErr)
		closeErr := units.CloseContext(ctx)
		phases.next(ctx, &phases.system, "", closeErr)
		err := errors.Join(stopErr, closeErr)
		if err != nil {
			err = fmt.Errorf("system manager shutdown: %w", err)
		}
		results <- err
	}()
	go func() {
		err := users.Shutdown(ctx)
		phases.next(ctx, &phases.users, "", err)
		if err != nil {
			err = fmt.Errorf("user host shutdown: %w", err)
		}
		results <- err
	}()
	var result error
	for i := 0; i < 2; i++ {
		result = errors.Join(result, <-results)
	}
	return errors.Join(result, ctx.Err())
}
