package journal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDaemonLogStallOverflowAndCleanup(t *testing.T) {
	root := t.TempDir()
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	log, err := OpenDaemonLog(root, func([]byte) error {
		once.Do(func() { close(entered) })
		<-release
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		unblock()
		_ = log.CloseContext(context.Background())
	})
	log.Record(DaemonEvent{Code: DaemonEventOpen})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("writer did not reach the stalled sink")
	}
	done := make(chan struct{})
	go func() {
		for i := 0; i < maxDaemonQueueRecords+8; i++ {
			log.Record(DaemonEvent{Code: DaemonEventLifecycleRejected, Unit: "work.service", Reason: "illegal transition"})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("enqueue waited on the stalled sink")
	}
	stats := log.Stats()
	if stats.DroppedRecords == 0 || stats.DroppedBytes == 0 {
		t.Fatalf("overflow was not counted: %+v", stats)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	started := time.Now()
	err = log.CloseContext(ctx)
	elapsed := time.Since(started)
	cancel()
	if err == nil || elapsed > time.Second {
		t.Fatalf("close blocked on the sink: err=%v elapsed=%s", err, elapsed)
	}
	unblock()
	select {
	case <-log.done:
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not release the file after the sink returned")
	}
	if err := os.Remove(log.path); err != nil {
		t.Fatal(err)
	}
	assertProtectedDaemonDir(t, filepath.Dir(log.path))
}

func TestDaemonLogKeepsTheWholeReason(t *testing.T) {
	root := t.TempDir()
	log, err := OpenDaemonLog(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	reasons := []string{
		"listen 127.0.0.1:8080: in use\nretry at 10:02:11 " + strings.Repeat("x", 600),
		"rejected Environment=TOKEN=1 for http://example.com/",
		strings.Repeat("é", MaxDaemonReasonBytes),         // cut between two characters
		strings.Repeat("\x01<\\", MaxDaemonReasonBytes/3), // longest as JSON
	}
	for _, reason := range reasons {
		log.Record(DaemonEvent{Code: DaemonEventStartupFailed, Unit: "work.service", Reason: reason})
	}
	log.Record(DaemonEvent{Code: "parser.dump", Reason: "unknown code"})
	log.RecordFields(map[string]string{"code": DaemonEventLifecycleRejected, "reason": "illegal transition", "extra": "unknown field"})
	accepted := log.Stats()
	if err := log.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenDaemonLog(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.CloseContext(context.Background()) }()
	for name, stats := range map[string]DaemonLogStats{"accepted": accepted, "reopened": reopened.Stats()} {
		if len(stats.Events) != 5 {
			t.Fatalf("%s: %d events", name, len(stats.Events))
		}
		if got, want := stats.Events[0].Reason, strings.Replace(reasons[0], "\n", " ", 1); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
		if got := stats.Events[1].Reason; got != reasons[1] {
			t.Errorf("%s: %q", name, got)
		}
		for _, ev := range stats.Events[2:4] {
			if len(ev.Reason) < 512 || len(ev.Reason) > MaxDaemonReasonBytes || !strings.HasSuffix(ev.Reason, "…") || strings.Contains(ev.Reason, "\uFFFD") {
				t.Errorf("%s: cut reason of %d bytes: %q", name, len(ev.Reason), ev.Reason)
			}
		}
	}
	body, err := os.ReadFile(log.path)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(body); strings.Contains(text, "parser.dump") || strings.Contains(text, "extra") {
		t.Fatalf("an unknown code or field was written: %s", text)
	}
}

// A load can report 16 units at once; every one of them has to fit the queue.
func TestDaemonLogQueueHoldsALoadOfLongReasons(t *testing.T) {
	release := make(chan struct{})
	log, err := OpenDaemonLog(t.TempDir(), func([]byte) error { <-release; return nil })
	if err != nil {
		t.Fatal(err)
	}
	for range 18 {
		log.Record(DaemonEvent{Code: DaemonEventConfigurationWarning, Unit: "work.service", Reason: strings.Repeat("x", 2000)})
	}
	if stats := log.Stats(); stats.DroppedRecords != 0 {
		t.Errorf("dropped %d records", stats.DroppedRecords)
	}
	close(release)
	if err := log.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Without its close record a clean stop would look like a crash.
func TestDaemonLogFullQueueKeepsTheCloseRecord(t *testing.T) {
	root := t.TempDir()
	release := make(chan struct{})
	log, err := OpenDaemonLog(root, func([]byte) error { <-release; return nil })
	if err != nil {
		t.Fatal(err)
	}
	log.Record(DaemonEvent{Code: DaemonEventOpen})
	for log.Stats().DroppedRecords == 0 {
		log.Record(DaemonEvent{Code: DaemonEventConfigurationWarning, Reason: "file invalid"})
	}
	log.Record(DaemonEvent{Code: DaemonEventClose})
	close(release)
	if err := log.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	next, err := OpenDaemonLog(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.CloseContext(context.Background()) }()
	if next.Unclosed() {
		t.Fatal("the close record was dropped")
	}
}

func TestDaemonLogEmitterSurvivesWriteFailure(t *testing.T) {
	root := t.TempDir()
	log, err := OpenDaemonLog(root, func([]byte) error {
		return errors.New("write daemon.log at 10:02:11: access denied")
	})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var got []DaemonEventView
	log.SetEmitter(func(view DaemonEventView) {
		mu.Lock()
		got = append(got, view)
		mu.Unlock()
	})
	log.Record(DaemonEvent{Code: DaemonEventStartupFailed, Reason: "listen failed"})
	log.Record(DaemonEvent{Code: DaemonEventStartupFailed, Reason: "rejected Environment=TOKEN=1"})
	if err := log.CloseContext(context.Background()); err == nil {
		t.Fatal("write failure was not reported")
	}
	if stats := log.Stats(); stats.LastError != "write daemon.log at 10:02:11: access denied" {
		t.Fatalf("last error %q", stats.LastError)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("emitted %d events", len(got))
	}
	if got[0].Code != DaemonEventStartupFailed || got[0].Reason != "listen failed" {
		t.Fatalf("first event %+v", got[0])
	}
	if got[1].Reason != "rejected Environment=TOKEN=1" {
		t.Fatalf("second event %+v", got[1])
	}
	if _, ok := PublicDetail("rejected Environment=TOKEN=1"); ok {
		t.Fatal("public detail accepted an environment assignment")
	}
	if detail, ok := PublicDetail("listen failed"); !ok || detail != "listen failed" {
		t.Fatalf("public detail %q ok=%v", detail, ok)
	}
}

func TestDaemonLogRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, DaemonDirName)); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenDaemonLog(root, nil); err == nil {
		t.Fatal("symlink daemon directory was accepted")
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 0 {
		t.Fatalf("escaped write: entries=%v err=%v", entries, err)
	}
}

func TestRecordDiagnosticKeepsTheWholeText(t *testing.T) {
	s := testStore(t)
	s.RecordDiagnostic("work.service", "inv", "rejected Environment=TOKEN=1")
	s.RecordNote(time.Now(), "work.service", "inv", "exited: exit status 1; ExecStop: dial 127.0.0.1:8080:\r\nrefused")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := s.Read("work.service")
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries=%d err=%v", len(entries), err)
	}
	if entries[0].Message != "rejected Environment=TOKEN=1" || entries[1].Message != "exited: exit status 1; ExecStop: dial 127.0.0.1:8080: refused" {
		t.Fatalf("entries: %+v", entries)
	}
}

func TestDaemonLogPersistsAdmissionHeld(t *testing.T) {
	root := t.TempDir()
	log, err := OpenDaemonLog(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	log.Record(DaemonEvent{Code: DaemonEventAdmissionHeld, Reason: "below compatibility floor"})
	if err := log.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(log.path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"daemon.admission-held"`) || !strings.Contains(string(body), "below compatibility floor") {
		t.Fatalf("admission hold not persisted: %s", body)
	}
}
