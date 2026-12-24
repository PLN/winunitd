package runtime

import (
	"errors"
	"testing"
)

type stoppableTestProcess struct {
	profileTestProcess
	asked int
}

func (p *stoppableTestProcess) RequestStop() error { p.asked++; return nil }

// Both launch paths return the manager inside the owner of its profile.
func TestStopRequestReachesTheManagerThroughItsProfile(t *testing.T) {
	var steps []string
	proc := &stoppableTestProcess{profileTestProcess: profileTestProcess{steps: &steps, alive: true}}
	owner, err := finishProfileLaunch("test", proc, &profileTestResource{steps: &steps}, nil)
	if err != nil {
		t.Fatal(err)
	}
	stopper, ok := owner.(UserManagerStopper)
	if !ok {
		t.Fatal("the profile owner hides the stop request")
	}
	if err := stopper.RequestStop(); err != nil || proc.asked != 1 {
		t.Fatalf("request: %v, asked %d", err, proc.asked)
	}
	owner, err = finishProfileLaunch("test", &profileTestProcess{steps: &steps, alive: true}, &profileTestResource{steps: &steps}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.(UserManagerStopper).RequestStop(); !errors.Is(err, ErrNoStopRequest) {
		t.Fatalf("a process without the request: %v", err)
	}
}
