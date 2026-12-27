package userlevel

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
)

const otherSID = "S-1-5-21-1-2-3-1002"

func allLevels(state string) map[protocol.Level]protocol.LevelStatus {
	levels := map[protocol.Level]protocol.LevelStatus{}
	for _, level := range protocol.Levels {
		levels[level] = protocol.LevelStatus{State: state}
	}
	return levels
}

func serviceFile(pid int) protocol.ServiceLevels {
	return protocol.ServiceLevels{Version: "0.7.0", PID: pid, Started: time.Now(), SessionAdmission: protocol.SessionAdmissionExplicit}
}

func fileNames(t *testing.T, s *Store) []string {
	t.Helper()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// A start of the service drops what the previous one left, the half-written
// file of a crash included.
func TestStoreAtAServiceStart(t *testing.T) {
	s, sid := newTestStore(t)
	if err := errors.Join(s.WriteAccount(sid, allLevels(protocol.LevelStateRunning)), s.WriteService(serviceFile(1))); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{otherSID + ".json", sid + ".json" + tempSuffix} {
		if err := os.WriteFile(filepath.Join(s.dir, name), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Clean(); err != nil {
		t.Fatal(err)
	}
	if names := fileNames(t, s); len(names) != 0 {
		t.Fatalf("left after a start: %v", names)
	}

	session, full := uint32(0), true
	retry := time.Now().Add(time.Minute).Round(time.Second)
	levels := map[protocol.Level]protocol.LevelStatus{
		protocol.LevelBackground: {State: protocol.LevelStateRunning, InstanceID: "5f0c", PID: 5092,
			Logon: protocol.LevelLogonS4U, LogonSession: &session, FullRights: &full},
		protocol.LevelSession: {State: protocol.LevelStateNotSignedIn, Code: protocol.LevelCodeNoSession, Reason: "nobody is signed in"},
		protocol.LevelSessionAdmin: {State: protocol.LevelStateWaiting, Code: protocol.LevelCodeLaunchFailed, Reason: "no",
			RetryAt: &retry},
	}
	if err := errors.Join(s.WriteAccount(sid, levels), s.WriteService(serviceFile(42))); err != nil {
		t.Fatal(err)
	}
	if names := fileNames(t, s); !slices.Equal(names, []string{sid + ".json", serviceFileName}) {
		t.Fatalf("files: %v", names)
	}
	account, err := readAccount(s.dir, sid)
	if err != nil {
		t.Fatal(err)
	}
	if got := account.Levels[protocol.LevelSessionAdmin].RetryAt; got == nil || !got.Equal(retry) {
		t.Fatalf("retry at %v, want %v", got, retry)
	}
	account.Levels[protocol.LevelSessionAdmin] = levels[protocol.LevelSessionAdmin] // the zone of a time can differ
	if account.SID != sid || account.Written.IsZero() || !reflect.DeepEqual(account.Levels, levels) {
		t.Fatalf("read back %+v", account)
	}
	if service, err := readService(s.dir); err != nil || service.PID != 42 {
		t.Fatalf("service: %+v %v", service, err)
	}

	if err := s.RemoveAccount(sid); err != nil {
		t.Fatal(err)
	}
	if _, err := readAccount(s.dir, sid); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a removed account: %v", err)
	}
}

// The service must not publish what a caller cannot decide by.
func TestStoreRefusesIncompleteContent(t *testing.T) {
	s, sid := newTestStore(t)
	missing := allLevels(protocol.LevelStateRunning)
	delete(missing, protocol.LevelSession)
	noState := allLevels(protocol.LevelStateRunning)
	noState[protocol.LevelSession] = protocol.LevelStatus{}
	noMode := serviceFile(42)
	noMode.SessionAdmission = ""
	for name, err := range map[string]error{
		"a level missing":    s.WriteAccount(sid, missing),
		"a level's state":    s.WriteAccount(sid, noState),
		"a path as SID":      s.WriteAccount(`..\`+sid, allLevels(protocol.LevelStateRunning)),
		"no process ID":      s.WriteService(serviceFile(0)),
		"no admission mode":  s.WriteService(noMode),
		"removal of no file": errors.Join(s.RemoveAccount("service"), nil),
	} {
		if err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	if names := fileNames(t, s); len(names) != 0 {
		t.Fatalf("written: %v", names)
	}
}

// Callers read while the service writes: each read has one whole file, and is
// never told that the file is missing or closed to it.
func TestReadDuringReplacement(t *testing.T) {
	s, sid := newTestStore(t)
	if err := s.WriteAccount(sid, allLevels(protocol.LevelStateRunning)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		var err error
		for i := 0; i < 200 && err == nil; i++ {
			err = s.WriteAccount(sid, allLevels([]string{protocol.LevelStateRunning, protocol.LevelStateWaiting}[i%2]))
		}
		done <- err
	}()
	for {
		if _, err := readAccount(s.dir, sid); err != nil {
			t.Error(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		default:
		}
	}
}
