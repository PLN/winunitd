//go:build windows

package runtime

import (
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// The production event needs SYSTEM as its creator; these are owned by the
// account that runs the test, which is the case a manager has to refuse.
func TestUserStopEventOwnerAndName(t *testing.T) {
	info, err := CurrentUserInfo()
	if err != nil {
		t.Fatal(err)
	}
	name := `Local\winunitd-test-user-stop-` + rand.Text()
	if asked, err := openUserStop(name, info.SID); asked != nil || err != nil {
		t.Fatalf("without an event: %v, %v", asked != nil, err)
	}
	sddl := "O:" + info.SID + "D:P(A;;GA;;;" + info.SID + ")"
	event, err := createUserStopEvent(name, sddl)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(event)
	if _, err := createUserStopEvent(name, sddl); !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		t.Fatalf("a taken name: %v", err)
	}

	if !strings.EqualFold(info.SID, localSystemSID) {
		if asked, err := openUserStop(name, localSystemSID); asked != nil || err == nil || !strings.Contains(err.Error(), info.SID) {
			t.Fatalf("somebody else's event was accepted: %v, %v", asked != nil, err)
		}
	}
	asked, err := openUserStop(name, info.SID)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-asked:
		t.Fatal("asked before the event was set")
	case <-time.After(20 * time.Millisecond):
	}
	if err := windows.SetEvent(event); err != nil {
		t.Fatal(err)
	}
	select {
	case <-asked:
	case <-time.After(5 * time.Second):
		t.Fatal("the request did not arrive")
	}
	late, err := openUserStop(name, info.SID)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-late:
	default:
		t.Fatal("a request from before the start is not seen at once")
	}
}
