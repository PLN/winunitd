//go:build windows

package runtime

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// WatchSessionsInterval is how often WatchSessions looks without a wakeup.
const WatchSessionsInterval = 2 * time.Second

// InteractiveSessions returns the IDs of the sessions that can have a user. Only
// a query of the user tells whether one is signed in. Session 0 and listen
// sockets are skipped.
func InteractiveSessions() ([]uint32, error) {
	sessions, err := enumerateSessions()
	if err != nil {
		return nil, err
	}
	return userSessionIDs(sessions), nil
}

// userSessionIDs leaves out only listen sockets: a signed-in session passes
// through the other states while it reconnects, and is no sign-out then.
func userSessionIDs(sessions []windows.WTS_SESSION_INFO) []uint32 {
	var ids []uint32
	for _, s := range sessions {
		if s.State != windows.WTSListen {
			ids = append(ids, s.SessionID)
		}
	}
	return ids
}

// enumerateSessions lists every session but session 0, in any state. The
// station names in the result are not valid.
func enumerateSessions() ([]windows.WTS_SESSION_INFO, error) {
	var info *windows.WTS_SESSION_INFO
	var count uint32
	if err := windows.WTSEnumerateSessions(0, 0, 1, &info, &count); err != nil {
		return nil, err
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(info)))
	if count > MaxInteractiveSessions {
		return nil, fmt.Errorf("session enumeration exceeds limit %d", MaxInteractiveSessions)
	}
	if count == 0 {
		return nil, nil
	}
	if info == nil {
		return nil, fmt.Errorf("session enumeration returned no data for %d sessions", count)
	}
	var out []windows.WTS_SESSION_INFO
	for _, s := range unsafe.Slice(info, int(count)) {
		if s.SessionID == 0 {
			continue
		}
		s.WindowStationName = nil // points into info
		out = append(out, s)
	}
	return out, nil
}

// sessionUsers maps every session to its user, empty while it has none or none
// is known yet. The sign-in screen is a session without a user, and the sign-in
// keeps its session ID.
func sessionUsers(prev map[uint32]string, sessions []windows.WTS_SESSION_INFO, userOf func(uint32) (string, error)) map[uint32]string {
	now := make(map[uint32]string, len(sessions))
	for _, s := range sessions {
		user := prev[s.SessionID]
		// A signed-in session passes through other states while it reconnects;
		// a sign-in is complete only in these two.
		if user != "" || s.State == windows.WTSActive || s.State == windows.WTSDisconnected {
			if got, err := userOf(s.SessionID); err == nil { // a failed query changes nothing
				user = got
			}
		}
		now[s.SessionID] = user
	}
	return now
}

// sessionChanges lists the sign-outs and then the sign-ins between two maps of
// sessionUsers. The end of a session counts as a sign-out even if its user was
// never seen: a unit may have started on the logon of a user who came and went
// between two looks.
func sessionChanges(prev, now map[uint32]string) []SessionChange {
	var out []SessionChange
	for id, user := range prev {
		if got, exists := now[id]; !exists || user != "" && !strings.EqualFold(got, user) {
			out = append(out, SessionChange{SessionID: id})
		}
	}
	for id, user := range now {
		if user != "" && !strings.EqualFold(prev[id], user) {
			out = append(out, SessionChange{SessionID: id, Logon: true})
		}
	}
	return out
}

// WatchSessions emits every sign-in and sign-out until ctx is done, starting
// with the users already signed in. It looks at once when wake receives, which
// the service does for every SCM session event, and otherwise every
// WatchSessionsInterval. Locking and disconnecting change nothing here.
func WatchSessions(ctx context.Context, wake <-chan struct{}, out chan<- SessionChange) {
	if out == nil {
		return
	}
	prev := map[uint32]string{}
	ticker := time.NewTicker(WatchSessionsInterval)
	defer ticker.Stop()
	for {
		if sessions, err := enumerateSessions(); err == nil {
			now := sessionUsers(prev, sessions, sessionUser)
			for _, change := range sessionChanges(prev, now) {
				select {
				case out <- change:
				case <-ctx.Done():
					return
				}
			}
			prev = now
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-ticker.C:
		}
	}
}
