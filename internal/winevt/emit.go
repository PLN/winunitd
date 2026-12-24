package winevt

import "github.com/PLN/winunitd/internal/journal"

// reportEvent is the platform reporter. Tests replace it; production uses ReportEvent.
var reportEvent = report

// Emit reports one accepted daemon-log record. It runs on the daemon-log
// writer, ignores reporting errors, and must not record another daemon event.
func Emit(view journal.DaemonEventView) {
	id, kind, insert := Format(view)
	reportEvent(id, kind, insert)
}

// EmitStartupFailure reports a startup failure when the daemon log cannot be
// opened. The same filter applies, but there is no log to point to. Reporting
// errors are ignored.
func EmitStartupFailure(reason string) {
	text, ok := journal.PublicDetail(reason)
	if !ok {
		text = "The reason was withheld from this log; run winunitd in a console to see it."
	}
	reportEvent(IDStartupFailed, KindError, text)
}
