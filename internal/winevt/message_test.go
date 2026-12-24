package winevt

import (
	"strings"
	"testing"

	"github.com/PLN/winunitd/internal/journal"
)

func TestRenderAndRedactDaemonEvents(t *testing.T) {
	text, ok := Render(IDStartupFailed, "listener unavailable")
	if !ok || text != "winunitd startup failed. listener unavailable\n" {
		t.Fatalf("startup render %q ok=%v", text, ok)
	}
	text, ok = Render(IDOpen, "ignored")
	if !ok || strings.Contains(text, "ignored") || !strings.Contains(text, "daemon opened") {
		t.Fatalf("open render %q", text)
	}
	if got := substitute("100%% full %1", []string{"ok"}); got != "100% full ok" {
		t.Fatalf("percent render %q", got)
	}

	id, kind, insert := Format(journal.DaemonEventView{Code: journal.DaemonEventStartupFailed, Reason: "listen failed"})
	if id != IDStartupFailed || kind != KindError || insert != "listen failed" {
		t.Fatalf("startup format id=%d kind=%d insert=%q", id, kind, insert)
	}
	id, kind, insert = Format(journal.DaemonEventView{Code: journal.DaemonEventStopFailed, Reason: "stopping units did not finish"})
	if id != IDStopFailed || kind != KindError || insert != "stopping units did not finish" {
		t.Fatalf("stop format id=%d kind=%d insert=%q", id, kind, insert)
	}
	id, kind, insert = Format(journal.DaemonEventView{Code: journal.DaemonEventConfigurationWarning, Unit: "work.service", Reason: "requires missing db.service"})
	if id != IDConfiguration || kind != KindWarning || insert != "work.service requires missing db.service" {
		t.Fatalf("configuration format id=%d kind=%d insert=%q", id, kind, insert)
	}
	_, _, insert = Format(journal.DaemonEventView{
		Code:   journal.DaemonEventStartupFailed,
		Reason: "rejected Environment=TOKEN=1",
	})
	if insert != withheld {
		t.Fatalf("environment assignment: %q", insert)
	}
	_, _, insert = Format(journal.DaemonEventView{
		Code:   journal.DaemonEventLifecycleRejected,
		Unit:   "work.service",
		Reason: "store-uri=example",
	})
	if insert != "work.service "+withheld {
		t.Fatalf("store uri: %q", insert)
	}
	// An event without a reason has none to point to.
	if _, _, insert = Format(journal.DaemonEventView{Code: journal.DaemonEventStopFailed}); insert != "" {
		t.Fatalf("empty reason: %q", insert)
	}
	remaining := -2
	burst := 3
	_, kind, insert = Format(journal.DaemonEventView{
		Code:                journal.DaemonEventStartLimit,
		Unit:                "work.service",
		RestartAttempt:      4,
		StartLimitBurst:     &burst,
		StartLimitRemaining: &remaining,
	})
	if kind != KindWarning || insert != "unit=work.service attempt=4 burst=3 remaining=-2" {
		t.Fatalf("start-limit format kind=%d insert=%q", kind, insert)
	}
	if id, _, _ := Format(journal.DaemonEventView{Code: "parser.dump"}); id != 0 {
		t.Fatal("unknown code was formatted")
	}
}

func TestEmitStartupFailureDropsSecrets(t *testing.T) {
	var gotID uint32
	var gotInsert string
	prev := reportEvent
	reportEvent = func(id uint32, _ Kind, insert string) {
		gotID = id
		gotInsert = insert
	}
	t.Cleanup(func() { reportEvent = prev })
	secret := "pass" + "word=hunter2"
	EmitStartupFailure("open failed " + secret)
	if gotID != IDStartupFailed || strings.Contains(gotInsert, "hunter2") || !strings.Contains(gotInsert, "withheld") {
		t.Fatalf("emitted id=%d insert=%q", gotID, gotInsert)
	}
	// The build identity on daemon.open stays in the daemon log; the event
	// text does not change.
	Emit(journal.DaemonEventView{Code: journal.DaemonEventOpen, Reason: "version 1.2.3 commit 0123456789abcdef"})
	if gotID != IDOpen || gotInsert != "" {
		t.Fatalf("open emit id=%d insert=%q", gotID, gotInsert)
	}
}
