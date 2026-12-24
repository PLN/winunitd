package manager

import "context"

// launchUnit drives one start past the graph: the unit gate, admission, the
// adapter and the outcome, without an operation around it.
func (m *Manager) launchUnit(ctx context.Context, name string) error {
	unlock := m.ops.lock(name)
	defer unlock()
	return m.launchUnitOwnedOp(ctx, name, nil, nil)
}

// beginRestart delivers a recovery request the way an exit watcher does.
func (m *Manager) beginRestart(request recoveryRequest) {
	if work := m.acceptRecovery(request); work != nil {
		m.runRecovery(work)
	}
}
