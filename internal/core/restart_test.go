package core

import (
	"testing"

	"github.com/PLN/winunitd/internal/unit"
)

func TestShouldRestart(t *testing.T) {
	t.Parallel()
	tests := []struct {
		policy unit.RestartPolicy
		kind   ExitKind
		want   bool
	}{
		{unit.RestartNo, ExitSuccess, false},
		{unit.RestartNo, ExitFailure, false},
		{unit.RestartNo, ExitAbnormal, false},
		{unit.RestartAlways, ExitSuccess, true},
		{unit.RestartAlways, ExitFailure, true},
		{unit.RestartAlways, ExitAbnormal, true},
		{unit.RestartOnFailure, ExitSuccess, false},
		{unit.RestartOnFailure, ExitFailure, true},
		{unit.RestartOnFailure, ExitAbnormal, true},
		{unit.RestartOnFailure, ExitWatchdog, true},
		{unit.RestartOnFailure, ExitResourceLimit, true},
		{unit.RestartAlways, ExitResourceLimit, true},
		{unit.RestartOnWatchdog, ExitResourceLimit, false},
		{unit.RestartNo, ExitResourceLimit, false},
		{unit.RestartOnWatchdog, ExitSuccess, false},
		{unit.RestartOnWatchdog, ExitFailure, false},
		{unit.RestartOnWatchdog, ExitWatchdog, true},
		{unit.RestartAlways, ExitWatchdog, true},
		{unit.RestartNo, ExitWatchdog, false},
		{"", ExitFailure, false},
	}
	for _, tt := range tests {
		got := ShouldRestart(tt.policy, tt.kind)
		if got != tt.want {
			t.Errorf("ShouldRestart(%q, %s) = %v, want %v", tt.policy, tt.kind, got, tt.want)
		}
	}
}

func TestStatusReason(t *testing.T) {
	t.Parallel()
	if StatusReason(ReasonResourceLimit) != ReasonResourceLimit {
		t.Fatal("resource-limit")
	}
	if StatusReason(ReasonSignalEquivalent) != ReasonSignalEquivalent {
		t.Fatal("signal-equivalent")
	}
	if StatusReason(ReasonStartLimit) != ReasonStartLimit {
		t.Fatal("start-limit")
	}
	if StatusReason(ReasonConfiguration) != ReasonConfiguration {
		t.Fatal("configuration")
	}
	if StatusReason("configuration: registry key is missing") != ReasonConfiguration {
		t.Fatal("configuration prefix")
	}
	if StatusReason("signal-equivalent: exit status 3221225477") != ReasonSignalEquivalent {
		t.Fatal("signal-equivalent prefix with ExitStatus")
	}
	if StatusReason("exit status 3221225477") != ReasonSignalEquivalent {
		t.Fatal("raw NTSTATUS ExitStatus string")
	}
	if StatusReason("exit status 2") != "" {
		t.Fatal("ordinary exit status is not signal-equivalent")
	}
	if StatusReason("main process exited") != "" {
		t.Fatal("other errors have no reason")
	}
	for text, want := range map[string]string{
		"start-limit: exit status 42":                 ReasonStartLimit,
		"resource-limit; ExecStop: timed out":         ReasonResourceLimit,
		"exit status 3221225477; ExecStop: timed out": ReasonSignalEquivalent,
		"exit status 42; notification cleanup: busy":  "",
	} {
		if got := StatusReason(text); got != want {
			t.Fatalf("StatusReason(%q) = %q, want %q", text, got, want)
		}
	}
	if StatusReason("start-limit-hit") != "" {
		t.Fatal("start-limit-hit is not the status reason token")
	}
}
