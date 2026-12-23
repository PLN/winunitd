package manager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/PLN/winunitd/internal/timers"
)

// shutdownPhases names what each half of a pass is doing, so that a deadline
// can say what did not finish.
type shutdownPhases struct {
	system, users atomic.Pointer[string]
}

func (p *shutdownPhases) pending() string {
	var names []string
	for _, half := range []*atomic.Pointer[string]{&p.system, &p.users} {
		if name := half.Load(); name != nil && *name != "" {
			names = append(names, *name)
		}
	}
	return strings.Join(names, " and ")
}

func setPhase(half *atomic.Pointer[string], name string) { half.Store(&name) }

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
		var phases shutdownPhases
		err := stops.wait(ctx, timers.DefaultClock(), stopKey{allSystem: units, allUsers: users}, 0, func() error {
			ownsPass.Store(true)
			return shutdownAllPass(ctx, units, users, &phases)
		})
		if ctx.Err() == nil && !ownsPass.Load() && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			continue
		}
		if pending := phases.pending(); pending != "" && ctx.Err() != nil {
			late := fmt.Errorf("%s did not finish: %w", pending, ctx.Err())
			if err == ctx.Err() {
				return late
			}
			return errors.Join(late, err)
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
	setPhase(&phases.system, "stopping units")
	setPhase(&phases.users, "stopping user managers")
	go func() {
		err := units.Shutdown(ctx)
		if ctx.Err() == nil {
			setPhase(&phases.system, "closing the system manager")
		}
		err = errors.Join(err, units.CloseContext(ctx))
		if ctx.Err() == nil {
			setPhase(&phases.system, "")
		}
		if err != nil {
			err = fmt.Errorf("system manager shutdown: %w", err)
		}
		results <- err
	}()
	go func() {
		err := users.Shutdown(ctx)
		if ctx.Err() == nil {
			setPhase(&phases.users, "")
		}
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
