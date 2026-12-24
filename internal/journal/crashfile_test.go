package journal

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
)

// The next run finds the trace of a crash once, and a run that did not crash
// leaves it where it is.
func TestCrashFileKeepsTheTraceOfTheLastCrash(t *testing.T) {
	if root := os.Getenv("WINUNITD_TEST_CRASH"); root != "" {
		if _, err := ArmCrashFile(root); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { panic("listen 127.0.0.1:8080: in use") }()
		<-done
	}
	root := t.TempDir()
	crash := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	crash.Env = append(os.Environ(), "WINUNITD_TEST_CRASH="+root)
	if out, err := crash.CombinedOutput(); err == nil {
		t.Fatalf("the child did not crash: %s", out)
	}
	t.Cleanup(func() { _ = debug.SetCrashOutput(nil, debug.CrashOptions{}) })
	want := "previous run crashed: panic: listen 127.0.0.1:8080: in use; trace in " + filepath.Join("daemon", "crash.prev.txt")
	for i, want := range []string{want, ""} {
		previous, err := ArmCrashFile(root)
		if err != nil || previous != want {
			t.Fatalf("start %d after the crash: %q, %v; want %q", i+1, previous, err, want)
		}
	}
	trace, err := os.ReadFile(filepath.Join(root, "daemon", "crash.prev.txt"))
	if err != nil || !strings.Contains(string(trace), "goroutine ") {
		t.Fatalf("trace: %v\n%s", err, trace)
	}
}

func TestCrashCauseSkipsWhatComesBeforeIt(t *testing.T) {
	trace := "runtime: goroutine stack exceeds 1000000000-byte limit\nfatal error: stack overflow\n\ngoroutine 1:\n"
	if got := crashCause([]byte(trace)); got != "fatal error: stack overflow" {
		t.Fatalf("cause %q", got)
	}
	if got := crashCause([]byte("Exception 0xc0000005 0x0 0x0\nPC=0x0\n")); got != "Exception 0xc0000005 0x0 0x0" {
		t.Fatalf("cause without a message line %q", got)
	}
}
