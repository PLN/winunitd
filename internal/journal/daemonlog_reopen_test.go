package journal

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func writeDaemonLogFile(t *testing.T, content []byte) (root, path string) {
	t.Helper()
	root = t.TempDir()
	path = DaemonLogPath(root)
	l, err := OpenDaemonLog(root, nil) // creates the protected directory
	if err != nil {
		t.Fatal(err)
	}
	if err := l.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return root, path
}

func TestDaemonLogKeepsItsSizeAfterFailedRotation(t *testing.T) {
	line, _, ok := encodeDaemonEvent(DaemonEvent{Code: DaemonEventOpen})
	if !ok {
		t.Fatal("encode")
	}
	line = append(line, '\n')
	root, path := writeDaemonLogFile(t, bytes.Repeat(line, maxDaemonFileBytes/len(line)))
	// A directory with content in the archive's place makes the rotation fail.
	if err := os.MkdirAll(filepath.Join(path+".1", "block"), 0o755); err != nil {
		t.Fatal(err)
	}
	l, err := OpenDaemonLog(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		l.Record(DaemonEvent{Code: DaemonEventLifecycleRejected, Unit: "example.service", Reason: "invalid transition"})
	}
	if err := l.CloseContext(context.Background()); err == nil {
		t.Fatal("the rotation did not fail")
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() > maxDaemonFileBytes || l.Stats().Errors != 5 {
		t.Errorf("size %d of at most %d, %d of 5 records reported as failed", fi.Size(), maxDaemonFileBytes, l.Stats().Errors)
	}
}

func TestDaemonLogEndsATornLastLine(t *testing.T) {
	root, _ := writeDaemonLogFile(t, []byte(`{"v":1,"timestamp":"`))
	l, err := OpenDaemonLog(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	l.Record(DaemonEvent{Code: DaemonEventOpen, Reason: "version 0.6.4"})
	if err := l.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	next, err := OpenDaemonLog(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer next.CloseContext(context.Background())
	if events := next.Stats().Events; len(events) != 1 || events[0].Reason != "version 0.6.4" {
		t.Errorf("events after a torn line: %+v", events)
	}
}
