package manager

import (
	"fmt"
	"strings"

	"github.com/PLN/winunitd/internal/core"
	"github.com/PLN/winunitd/internal/journal"
)

// configWarningReason fits text into one record of the daemon log and event
// 1006, which show unit and reason together and drop text they do not accept.
func configWarningReason(unit, text, fallback string) string {
	text = strings.TrimSpace(text)
	if room := max(0, journal.MaxDaemonReasonBytes-len(unit)-1); len(text) > room {
		text = strings.TrimSpace(strings.ToValidUTF8(text[:room], ""))
	}
	if text != "" {
		if _, ok := journal.PublicDetail(unit + " " + text); ok {
			return text
		}
	}
	return fallback
}

// warnStopConflict records that a stop plan ignored contradicting waits. The
// plan still stops every unit. Recording does not block, so m.mu may be held.
func (m *Manager) warnStopConflict(plan *core.Transaction) {
	c := plan.StopConflict()
	if c == nil {
		return
	}
	kind := "Requires/BindsTo/PartOf"
	if c.Ordering {
		kind = "After/Before"
	}
	text := fmt.Sprintf("stop order conflict with %s (%s), waits ignored in this stop: %d", c.Other, kind, c.Dropped)
	m.RecordDaemonEvent(journal.DaemonEvent{
		Code:   journal.DaemonEventConfigurationWarning,
		Unit:   c.Unit,
		Reason: configWarningReason(c.Unit, text, "stop order conflict"),
	})
}
