package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/journal"
	"github.com/PLN/winunitd/internal/manager"
)

func TestNoteStartupFailureWritesDaemonLog(t *testing.T) {
	root := t.TempDir()
	noteStartupFailure(root, nil, errors.New("listen: pipe busy"))
	noteStartupFailure(root, nil, context.Canceled)
	noteStartupFailure(root, nil, errors.New("listen 127.0.0.1:8080: in use"))
	body, err := os.ReadFile(journal.DaemonLogPath(root))
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if strings.Count(text, journal.DaemonEventStartupFailed) != 2 {
		t.Fatalf("startup records = %d\n%s", strings.Count(text, journal.DaemonEventStartupFailed), text)
	}
	if !strings.Contains(text, "pipe busy") || !strings.Contains(text, "listen 127.0.0.1:8080: in use") {
		t.Fatalf("reason missing: %s", text)
	}
	if strings.Contains(text, "context canceled") {
		t.Fatalf("cancellation persisted: %s", text)
	}
}

func TestNoteStartupFailureUsesOpenManagerLog(t *testing.T) {
	root := t.TempDir()
	var seen []journal.DaemonEventView
	m, err := manager.New(manager.Config{
		BaseDir: root,
		DaemonEventEmit: func(view journal.DaemonEventView) {
			seen = append(seen, view)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	noteStartupFailure(root, m, errors.New("listen: unavailable"))
	noteStartupFailure(root, m, context.Canceled)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := m.CloseContext(ctx); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(journal.DaemonLogPath(root))
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if !strings.Contains(text, journal.DaemonEventStartupFailed) || !strings.Contains(text, "unavailable") {
		t.Fatalf("manager log missing startup failure: %s", text)
	}
	found := false
	for _, view := range seen {
		if view.Code == journal.DaemonEventStartupFailed && view.Reason == "listen: unavailable" {
			found = true
		}
	}
	if !found {
		t.Fatalf("emitter missed startup failure: %+v", seen)
	}
}

// A failed stop leaves one readable record per failure.
func TestNoteStopFailureWritesDaemonLog(t *testing.T) {
	root := t.TempDir()
	noteStopFailure(root, nil)
	if _, err := os.Stat(journal.DaemonLogPath(root)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a clean stop wrote the daemon log: %v", err)
	}
	noteStopFailure(root, errors.Join(
		errors.New("shutdown: work.service: ExecStop launch did not return"),
		errors.New("close daemon job: "+strings.Repeat("x", 300)),
		errors.New("rejected Environment=TOKEN=1"),
	))
	body, err := os.ReadFile(journal.DaemonLogPath(root))
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if strings.Count(text, journal.DaemonEventStopFailed) != 3 {
		t.Fatalf("stop failure records:\n%s", text)
	}
	for _, want := range []string{"work.service: ExecStop launch did not return", "close daemon job: " + strings.Repeat("x", 300), "rejected Environment=TOKEN=1"} {
		if !strings.Contains(text, want) {
			t.Errorf("records lack %q:\n%s", want, text)
		}
	}
}

// A record that hangs inside the OS neither keeps the service from ending nor
// the other record from being written.
func TestStopRecordsAreBoundedAndIndependent(t *testing.T) {
	stuck := make(chan struct{})
	defer close(stuck)
	written := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	returned := make(chan struct{})
	go func() {
		runBounded(ctx, func() { <-stuck }, func() { close(written) })
		close(returned)
	}()
	for name, done := range map[string]chan struct{}{"other record": written, "wait": returned} {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("a stuck record blocked the %s", name)
		}
	}
}
