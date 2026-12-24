package timers

// A single reserved loader drains pending arms. Disarm/rearm can invalidate an
// observation while storage is blocked, without creating additional workers.
func (e *Engine) loadPending() {
	defer e.storageWork.Done()
	for {
		e.mu.Lock()
		var next *armed
		if e.running {
			for _, a := range e.armed {
				if a.loading {
					next = a
					break
				}
			}
		}
		if next == nil {
			e.loading = false
			e.mu.Unlock()
			return
		}
		name := next.spec.Name
		e.mu.Unlock()
		e.storageIO.Lock()
		e.mu.Lock()
		current := e.running && e.armed[name] == next && next.loading
		e.mu.Unlock()
		if !current {
			e.storageIO.Unlock()
			continue
		}
		rt, err := e.store.LoadChecked(name)
		if err == nil {
			err = e.recordFirstArm(next, &rt)
		}
		message := ""
		if err != nil {
			message = err.Error()
		}
		e.mu.Lock()
		if e.running && e.armed[name] == next && next.loading {
			next.loading = false
			if err != nil {
				next.storageError = message
			} else {
				rt.LastUnitActive = next.rt.LastUnitActive
				e.resumeBoot(next.spec, &rt)
				next.rt = rt
				next.storageError = ""
				if rt.Activation.Result == "pending" {
					if !next.spec.Persistent || len(next.spec.OnCalendar) == 0 || next.spec.Unit != rt.Activation.Unit {
						next.storageError = "pending activation does not match the current persistent calendar target"
					} else {
						next.retry = &pendingRetry{event: Fire{Name: name, Unit: rt.Activation.Unit, Token: next.token, ActivationID: rt.Activation.ID}, after: e.clk.sinceStart()}
					}
				}
			}
			e.rescheduleLocked(next)
			e.kickLocked()
		}
		e.mu.Unlock()
		e.storageIO.Unlock()
	}
}

// recordFirstArm keeps when a persistent calendar timer without a run was first
// armed, so that a first time missed while the machine was off is caught up. A
// pending activation is a run already, and can still be refused as it is.
func (e *Engine) recordFirstArm(a *armed, rt *Runtime) error {
	e.mu.Lock()
	spec := a.spec
	current := e.running && e.armed[spec.Name] == a && a.loading
	e.mu.Unlock()
	if !current || !spec.Persistent || len(spec.OnCalendar) == 0 ||
		!lastRun(*rt).IsZero() || !rt.ArmedAt.IsZero() || rt.Activation.Result == "pending" {
		return nil
	}
	rt.ArmedAt = e.clk.now()
	return e.store.Save(spec.Name, *rt)
}

// resumeBoot continues where a previous manager of this Windows boot stopped.
func (e *Engine) resumeBoot(spec Spec, rt *Runtime) {
	if rt.Boot.ID == 0 || rt.Boot.ID != e.clk.BootID || rt.Boot.Unit != spec.Unit {
		rt.Boot = BootRecord{}
		return
	}
	rt.FiredBoot = rt.Boot.Delivered
	if spec.OnUnitActiveSecSet && rt.LastUnitActive.IsZero() {
		rt.LastUnitActive = rt.Boot.Active
	}
}

// The callback slot or explicit result operation owns this wait. Serializing
// reads and writes prevents a stale write from overtaking a replacement load.
// Decision locks remain free throughout the filesystem call.
func (e *Engine) persist(event Fire, rt Runtime) bool {
	e.storageIO.Lock()
	defer e.storageIO.Unlock()
	e.mu.Lock()
	a := e.armed[event.Name]
	current := e.running && a != nil && a.token == event.Token && a.storageError == ""
	if current && event.ActivationID != "" {
		current = a.rt.Activation.ID == event.ActivationID
	}
	e.mu.Unlock()
	if !current {
		return false
	}
	err := e.store.Save(event.Name, rt)
	message := ""
	if err != nil {
		message = err.Error()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.running || e.armed[event.Name] != a || a.token != event.Token {
		return false
	}
	if err != nil {
		a.storageError = message
		e.rescheduleLocked(a)
		e.kickLocked()
		return false
	}
	return true
}
