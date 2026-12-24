package journal

import (
	"strings"
	"time"
	"unicode/utf8"
)

const maxDiagnosticMessage = 4096

// RecordDiagnostic queues a daemon decision without filesystem or console I/O.
// Callers supply the accepted unit/invocation identity. One shared queue group
// has the same byte/record allowance and loss accounting as workload capture;
// Store.Close joins accepted records. Messages are bounded UTF-8 copies,
// kept as one line. The daemon log enqueue does not wait on its sink.
func (s *Store) RecordDiagnostic(unit, invocation, message string) {
	s.recordDaemonLine(time.Now(), unit, invocation, message, SeverityErr, true)
}

// RecordNote is the unit-journal half of RecordDiagnostic at info severity: a
// daemon line about an invocation that is not a rejected decision, such as
// the logon it started with. The time is that of the event, which can be before
// that of the lines already written. The daemon log does not see it.
func (s *Store) RecordNote(at time.Time, unit, invocation, message string) {
	s.recordDaemonLine(at, unit, invocation, message, SeverityInfo, false)
}

func (s *Store) recordDaemonLine(at time.Time, unit, invocation, message, severity string, daemonLog bool) {
	if s == nil {
		return
	}
	message = lineBreaks.Replace(message)
	partial := len(message) > maxDiagnosticMessage
	if partial {
		message = message[:maxDiagnosticMessage]
	}
	message = strings.ToValidUTF8(message, "\uFFFD")
	if len(message) > maxDiagnosticMessage {
		partial = true
		message = message[:maxDiagnosticMessage]
		for !utf8.ValidString(message) {
			message = message[:len(message)-1]
		}
	}
	origin := s.snapshotOrigin()
	s.enqueue(Entry{
		Timestamp: at.UTC(), Unit: strings.Clone(canonicalUnit(unit)),
		InvocationID: strings.Clone(invocation), Message: strings.Clone(message),
		Stream: "daemon", Severity: severity, Partial: partial,
		Session: origin.Session, UserSID: origin.UserSID,
	}, &s.diagnostics)
	if !daemonLog {
		return
	}
	if log := s.daemonLog.Load(); log != nil {
		log.Record(DaemonEvent{
			Code: DaemonEventLifecycleRejected, Unit: unit, InvocationID: invocation, Reason: message,
		})
	}
}
