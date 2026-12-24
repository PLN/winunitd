//go:build windows

package runtime

import (
	"io"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/unit"
	"golang.org/x/sys/windows"
)

// burstBytes is what the "burst" helper writes to each stream before it ends:
// more than a pipe holds.
const burstBytes = 64 << 10

// A reader that is behind when the program has ended still gets every byte.
func TestStopLetsReadersTakeTheLastOutput(t *testing.T) {
	p := startHelper(t, "burst", unit.TypeSimple, 0)
	const behind = 1000 // stays in the pipe until Stop runs
	release := make(chan struct{})
	type result struct {
		n   int
		err error
	}
	results := make(chan result, 2)
	for _, r := range []io.Reader{p.Stdout(), p.Stderr()} {
		go func() {
			n, err := io.ReadFull(r, make([]byte, burstBytes-behind))
			if err == nil {
				<-release
				var rest []byte
				rest, err = io.ReadAll(r)
				n += len(rest)
			}
			results <- result{n, err}
		}()
	}
	if err := p.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(200*time.Millisecond, func() { close(release) })
	if err := p.Stop(10 * time.Second); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got := <-results; got.err != nil || got.n != burstBytes {
			t.Errorf("read %d of %d bytes: %v", got.n, burstBytes, got.err)
		}
	}
}

// A process outside the job can hold the pipe open. Stop then waits for half of
// its limit, and a retry after a failed close does not wait again.
func TestStopBoundsTheWaitForHeldOutput(t *testing.T) {
	p := startHelper(t, "sleep", unit.TypeSimple, 0).(*winProc)
	r, w, err := makeStdPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(w)
	if err := p.stdout.Close(); err != nil {
		t.Fatal(err)
	}
	p.stdout = newOwnedOutput(r, "held")
	read := make(chan error, 1)
	stdout := p.Stdout()
	go func() { _, err := io.Copy(io.Discard, stdout); read <- err }()

	process := p.process
	if err := windows.SetHandleInformation(process, protectHandleFromClose, protectHandleFromClose); err != nil {
		t.Fatal(err)
	}
	begun := time.Now()
	err = p.Stop(time.Second)
	first := time.Since(begun)
	if clearErr := windows.SetHandleInformation(process, protectHandleFromClose, 0); clearErr != nil {
		t.Fatal(clearErr)
	}
	if err == nil {
		t.Fatal("protected process handle close reported success")
	}
	if first < 300*time.Millisecond || first > 900*time.Millisecond {
		t.Errorf("stop took %v, want about half of its limit of 1s", first)
	}
	begun = time.Now()
	if err := p.Stop(time.Second); err != nil {
		t.Fatal(err)
	}
	if again := time.Since(begun); again > 300*time.Millisecond {
		t.Errorf("retry waited for the output again: %v", again)
	}
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		t.Fatal("reader survived the close")
	}
}

// The desktop helper lives on after its one line of output. Releasing it is
// part of every stop of a User= unit and must not wait for the end of a stream
// that nobody reads.
func TestUserDesktopReleaseDoesNotWaitForOutput(t *testing.T) {
	lease := &userDesktopLease{helper: startHelper(t, "hello", unit.TypeSimple, 0)}
	if err := lease.readReady("hello-stdout\n", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	begun := time.Now()
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(begun); took > time.Second {
		t.Fatalf("release took %v", took)
	}
}
