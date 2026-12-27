//go:build windows

package userlevel

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/PLN/winunitd/internal/protocol"
	"golang.org/x/sys/windows"
)

// newTestStore is a store in a temporary directory and the SID of this
// process. Only a process with full rights can name Administrators as owner and
// use the directory after that; any other owns the files itself, in a directory
// of its own.
func newTestStore(t *testing.T) (s *Store, sid string) {
	t.Helper()
	sid, err := protocol.CurrentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	elevated := windows.GetCurrentProcessToken().IsElevated()
	if !elevated {
		if err := os.Mkdir(Dir(base), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if s, err = NewStore(base); err != nil {
		t.Fatal(err)
	}
	if !elevated {
		s.owner = sid
	}
	return s, sid
}

func checkProtection(t *testing.T, path, want string) {
	t.Helper()
	const parts = windows.OWNER_SECURITY_INFORMATION | windows.DACL_SECURITY_INFORMATION
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, parts)
	if err != nil {
		t.Fatal(err)
	}
	wanted, err := windows.SecurityDescriptorFromString(want) // names well-known accounts as sd does
	if err != nil {
		t.Fatal(err)
	}
	control, _, err := sd.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		t.Errorf("%s inherits access: %v %v", path, sd, err)
	}
	if err := sd.SetControl(windows.SE_DACL_AUTO_INHERITED, 0); err != nil {
		t.Fatal(err)
	}
	if sd.String() != wanted.String() {
		t.Errorf("%s: %v, want %v", path, sd, wanted)
	}
}

// The files replace older ones and still have the access they were made with:
// the account reads its own file, a signed-in user service.json.
func TestStoreProtection(t *testing.T) {
	s, sid := newTestStore(t)
	for range 2 {
		if err := errors.Join(s.WriteAccount(sid, allLevels(protocol.LevelStateRunning)), s.WriteService(serviceFile(42))); err != nil {
			t.Fatal(err)
		}
	}
	service := "O:" + s.owner + "D:P(A;;FA;;;SY)(A;;FA;;;BA)"
	checkProtection(t, filepath.Join(s.dir, sid+".json"), service+"(A;;FR;;;"+sid+")")
	checkProtection(t, filepath.Join(s.dir, serviceFileName), service+"(A;;FR;;;AU)")
	if s.owner == "BA" {
		checkProtection(t, s.dir, "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	}
}

// The file of another account is closed to a process without full rights, and
// that is not taken for an absent file.
func TestReadAnotherAccountsFile(t *testing.T) {
	if windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("requires a process without full rights: administrators may read every file")
	}
	s, sid := newTestStore(t)
	f, err := createFile(filepath.Join(s.dir, otherSID+".json"), "O:"+sid+"D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FR;;;"+otherSID+")")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := ReadAccount(s.dir, otherSID); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("got %v", err)
	}
}

// closeFile makes a file that this process may not read.
func closeFile(t *testing.T, dir, name string) {
	t.Helper()
	sid, err := protocol.CurrentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	f, err := createFile(filepath.Join(dir, name), "O:"+sid+"D:P(D;;FR;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
}
