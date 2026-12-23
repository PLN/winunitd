package main

import (
	"context"
	"strings"
	"time"

	"github.com/PLN/winunitd/internal/journal"
	"github.com/PLN/winunitd/internal/manager"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/winevt"
)

// noteStartupFailure records a failure that happens before the service is
// ready. Cancellation and a running listener are not startup failures.
// When the manager exists, its daemon log is the record and the close path
// drains it. Otherwise this opens that log just long enough to accept one
// event, and reports directly if the log cannot be opened.
func noteStartupFailure(base string, m *manager.Manager, err error) {
	if err == nil || runtime.IsCancellation(err) {
		return
	}
	ev := journal.DaemonEvent{Code: journal.DaemonEventStartupFailed, Reason: err.Error()}
	if m != nil {
		m.RecordDaemonEvent(ev)
		return
	}
	if strings.TrimSpace(base) == "" {
		winevt.EmitStartupFailure(err.Error())
		return
	}
	if !recordClosedDaemonLog(base, ev) {
		winevt.EmitStartupFailure(err.Error())
	}
}

// maxStopFailures bounds the events one failed stop records.
const maxStopFailures = 8

// noteStopFailure records why the daemon did not stop cleanly, one event per
// failure. A service has no standard error, so without this the reason is lost
// with the process. The manager has closed its daemon log by then, or is still
// stuck before that, so this opens the log again.
func noteStopFailure(base string, err error) {
	if err == nil || strings.TrimSpace(base) == "" {
		return
	}
	var events []journal.DaemonEvent
	for _, line := range strings.Split(err.Error(), "\n") {
		if len(events) == maxStopFailures {
			break
		}
		if reason := stopFailureReason(line); reason != "" {
			events = append(events, journal.DaemonEvent{Code: journal.DaemonEventStopFailed, Reason: reason})
		}
	}
	if recordClosedDaemonLog(base, events...) {
		return
	}
	for _, ev := range events {
		winevt.Emit(journal.DaemonEventView{Code: ev.Code, Reason: ev.Reason})
	}
}

// stopFailureReason fits one failure into the log's reason field, which drops
// longer text altogether.
func stopFailureReason(line string) string {
	line = strings.TrimSpace(line)
	if len(line) > journal.MaxDaemonReasonBytes {
		line = strings.ToValidUTF8(line[:journal.MaxDaemonReasonBytes], "")
	}
	if line == "" {
		return ""
	}
	if reason, ok := journal.PublicDetail(line); ok {
		return reason
	}
	return "a failure whose text the log does not accept"
}

// recordClosedDaemonLog opens the daemon log just long enough to write events.
// It reports false when the log cannot be opened. The wait is bounded.
func recordClosedDaemonLog(base string, events ...journal.DaemonEvent) bool {
	log, err := journal.OpenDaemonLog(base, nil)
	if err != nil {
		return false
	}
	log.SetEmitter(winevt.Emit)
	for _, ev := range events {
		log.Record(ev)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = log.CloseContext(ctx)
	return true
}
