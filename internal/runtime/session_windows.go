//go:build windows

package runtime

import (
	"context"
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// WatchSessionsInterval is how often WatchSessions looks without a wakeup.
const WatchSessionsInterval = 2 * time.Second

// InteractiveSessions returns session IDs that are logged on (active,
// connected, or disconnected). Session 0 and listen sockets are skipped.
func InteractiveSessions() ([]uint32, error) {
	sessions, err := enumerateSessions()
	if err != nil {
		return nil, err
	}
	var ids []uint32
	for _, s := range sessions {
		switch s.State {
		case windows.WTSActive, windows.WTSConnected, windows.WTSDisconnected:
			ids = append(ids, s.SessionID)
		}
	}
	return ids, nil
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

// signedInSessions maps each session that has a user to that user. The sign-in
// screen is a session without one, and the sign-in keeps its session ID.
func signedInSessions(prev map[uint32]string) (map[uint32]string, error) {
	sessions, err := enumerateSessions()
	if err != nil {
		return nil, err
	}
	return signedIn(prev, sessions, sessionUser), nil
}

func signedIn(prev map[uint32]string, sessions []windows.WTS_SESSION_INFO, userOf func(uint32) (string, error)) map[uint32]string {
	now := make(map[uint32]string, len(sessions))
	for _, s := range sessions {
		was, known := prev[s.SessionID]
		// A signed-in session passes through other states while it reconnects.
		if !known && s.State != windows.WTSActive && s.State != windows.WTSDisconnected {
			continue
		}
		user, err := userOf(s.SessionID)
		if err != nil {
			user = was // unknown is no change
		}
		if user != "" {
			now[s.SessionID] = user
		}
	}
	return now
}

// sessionChanges lists the sign-outs and then the sign-ins between two maps of
// signedInSessions.
func sessionChanges(prev, now map[uint32]string) []SessionChange {
	var out []SessionChange
	for id, user := range prev {
		if now[id] != user {
			out = append(out, SessionChange{SessionID: id})
		}
	}
	for id, user := range now {
		if prev[id] != user {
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
		if now, err := signedInSessions(prev); err == nil {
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
