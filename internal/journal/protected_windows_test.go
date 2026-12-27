//go:build windows

package journal

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// The logs of a manager with full rights leave out its account and carry the
// high label, also a file that was there before with other permissions.
func TestProtectedFilesLeaveOutTheAccount(t *testing.T) {
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	if enabled, err := windows.Token(0).IsMember(admins); err != nil || !enabled {
		t.Skipf("needs a process with Administrators enabled to write protected files (enabled=%t, %v)", enabled, err)
	}
	ProtectFiles()
	t.Cleanup(func() { protectedFiles.Store(false) })

	root := permissiveJournalParent(t)
	log, err := OpenDaemonLog(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	log.Record(DaemonEvent{Code: DaemonEventOpen})
	if err := log.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}

	s, err := Open(filepath.Join(root, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	const name = "protected.service"
	archive := s.path(name) + ".1"
	if err := os.WriteFile(archive, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.append(Entry{Unit: name, Message: "one"}); err != nil {
		t.Fatal(err)
	}
	if err := s.syncUnit(name); err != nil {
		t.Fatal(err)
	}

	for path, directory := range map[string]bool{
		filepath.Dir(DaemonLogPath(root)): true, DaemonLogPath(root): false, s.path(name): false, archive: false,
	} {
		sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.LABEL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		want := "D:P(A;;FA;;;SY)(A;;FA;;;BA)S:(ML;;NW;;;HI)"
		if directory {
			want = "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)S:(ML;OICI;NW;;;HI)"
		}
		// Windows marks what it stored as passed on automatically.
		if got := strings.NewReplacer("D:PAI", "D:P", "S:AI", "S:").Replace(sd.String()); got != want {
			t.Errorf("%s: %s, want %s", filepath.Base(path), got, want)
		}
	}
}
