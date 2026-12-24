package manager

import (
	"context"

	"github.com/PLN/winunitd/internal/protocol"
)

// Boot starts default.target, which pulls in enabled Wants=/Requires=
// (DESIGN.md §12). Units on disk that are not enabled are not started.
// Neither are units that cannot run as configured; the others still start.
func (m *Manager) Boot(ctx context.Context) (*protocol.UnitResult, error) {
	return m.startUsable(ctx, DefaultTarget)
}

// startUsable starts a target without the enabled units that need a missing
// one. An explicit start of such a unit fails instead.
func (m *Manager) startUsable(ctx context.Context, target string) (*protocol.UnitResult, error) {
	return m.startOperation(ctx, target, nil, startBoot)
}
