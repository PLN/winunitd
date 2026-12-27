package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Without developer mode only an elevated process may create symbolic links.
var errNoSymlinks error = windows.ERROR_PRIVILEGE_NOT_HELD

func ownSID(t *testing.T) string {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	return user.User.Sid.String()
}

func descriptorOf(t *testing.T, path string) string {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.LABEL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		t.Fatal(err)
	}
	return normalText(owner.String(), sd)
}

func wantDescriptor(t *testing.T, path, sddl string) {
	t.Helper()
	want, err := normalDescriptor(sddl)
	if err != nil {
		t.Fatal(err)
	}
	if got := descriptorOf(t, path); got != want {
		t.Errorf("%s has %s, want %s", path, got, want)
	}
}

func setDescriptor(t *testing.T, path, sddl string) {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, storeSetAccess, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(h), path)
	if err := errors.Join(setStoreEntry(f, sddl), f.Close()); err != nil {
		t.Fatal(err)
	}
}

// ownStore prepares stores with the test's own account in the place of
// Administrators, which any account may do in its own directory. Open stores
// also admit everyone, closed ones do not.
type ownStore struct {
	root, sid, store string
	open, closed     storeSecurity
}

func newOwnStore(t *testing.T) ownStore {
	t.Helper()
	sid := ownSID(t)
	security := func(extraDir, extraFile string) storeSecurity {
		const label = ";NW;;;ME)"
		return storeSecurity{
			dir:     "O:" + sid + "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;" + sid + ")" + extraDir + "S:(ML;OICI" + label,
			file:    "O:" + sid + "D:P(A;;FA;;;SY)(A;;FA;;;" + sid + ")" + extraFile + "S:(ML;" + label,
			interim: "O:" + sid + "D:P(A;OICI;FA;;;" + sid + ")S:(ML;OICI" + label,
			owners:  []string{localSystemSID, administratorsSID, sid},
		}
	}
	root := t.TempDir()
	closed := security("", "")
	closed.label = "ME"
	return ownStore{
		root: root, sid: sid, store: filepath.Join(root, UserStoresDir, sid, "background"),
		open: security("(A;OICI;FA;;;WD)", "(A;;FA;;;WD)"), closed: closed,
	}
}

func (s ownStore) prepare(security storeSecurity) error {
	parent := "O:" + s.sid + "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;" + s.sid + ")"
	return prepareStoreAs(context.Background(), s.root, s.sid, "background", parent, security.owners, security)
}

func (s ownStore) want(t *testing.T, security storeSecurity) {
	t.Helper()
	wantDescriptor(t, s.store, security.dir)
	wantDescriptor(t, filepath.Join(s.store, "units"), security.dir)
	wantDescriptor(t, filepath.Join(s.store, "units", "a.service"), security.file)
	wantDescriptor(t, filepath.Join(s.store, "runtime", "timers", "a.timer.json"), security.file)
}

func TestStoreTreeIsSetFileByFile(t *testing.T) {
	s := newOwnStore(t)
	if err := s.prepare(s.open); err != nil {
		t.Fatal(err)
	}
	wantDescriptor(t, s.store, s.open.dir)
	writeTestFile(t, filepath.Join(s.store, "units", "a.service"), "a")
	writeTestFile(t, filepath.Join(s.store, "runtime", "timers", "a.timer.json"), "{}")

	if err := s.prepare(s.closed); err != nil {
		t.Fatal(err)
	}
	s.want(t, s.closed)
	if err := s.prepare(s.open); err != nil {
		t.Fatal(err)
	}
	s.want(t, s.open)

	// A change that was cut short left the store with the interim descriptor.
	setDescriptor(t, s.store, s.closed.interim)
	if err := s.prepare(s.closed); err != nil {
		t.Fatal(err)
	}
	s.want(t, s.closed)

	// A file that was moved in kept the label of where it came from.
	setDescriptor(t, filepath.Join(s.store, "units", "a.service"), "O:"+s.sid+"D:P(A;;FA;;;"+s.sid+")(A;;FA;;;WD)S:(ML;;NW;;;LW)")
	if err := s.prepare(s.closed); err != nil {
		t.Fatal(err)
	}
	s.want(t, s.closed)
	if data, err := os.ReadFile(filepath.Join(s.store, "units", "a.service")); err != nil || string(data) != "a" {
		t.Fatalf("content after the changes: %q %v", data, err)
	}
}

func TestStoreRefusesLinksAndStrangers(t *testing.T) {
	refused := func(s ownStore, security storeSecurity, want string) {
		t.Helper()
		if err := s.prepare(security); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
	outside := filepath.Join(t.TempDir(), "outside")
	writeTestFile(t, filepath.Join(outside, "file"), "outside")
	before := descriptorOf(t, filepath.Join(outside, "file"))

	s := newOwnStore(t)
	if err := s.prepare(s.open); err != nil {
		t.Fatal(err)
	}
	makeAdmissionJunction(t, filepath.Join(s.store, "units"), outside)
	refused(s, s.closed, "is a reparse point")

	s = newOwnStore(t)
	if err := s.prepare(s.open); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(outside, "file"), filepath.Join(s.store, "a.service")); err != nil {
		t.Fatal(err)
	}
	refused(s, s.closed, "hard link")

	s = newOwnStore(t)
	if err := os.MkdirAll(filepath.Join(s.root, UserStoresDir), 0o755); err != nil {
		t.Fatal(err)
	}
	makeAdmissionJunction(t, filepath.Join(s.root, UserStoresDir, s.sid), outside)
	refused(s, s.closed, "is a reparse point")

	s = newOwnStore(t)
	if err := s.prepare(s.open); err != nil {
		t.Fatal(err)
	}
	strangers := s.closed
	strangers.owners = []string{localSystemSID}
	refused(s, strangers, "is owned by")

	if after := descriptorOf(t, filepath.Join(outside, "file")); after != before {
		t.Fatalf("a file outside the store changed from %s to %s", before, after)
	}
}

// requireFullRights skips where Windows does not let the test assign files to
// Administrators or set the high label.
func requireFullRights(t *testing.T) {
	t.Helper()
	if admin, err := tokenHasFullRights(testUserToken(t)); err != nil {
		t.Fatal(err)
	} else if !admin {
		t.Skip("requires a test process with Administrators enabled (elevated)")
	}
}

// packagedDataRoot has the protection that the package gives the data root.
func packagedDataRoot(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "winunitd")
	sd, err := windows.SecurityDescriptorFromString(storeParentSDDL)
	if err != nil {
		t.Fatal(err)
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.CreateDirectory(p, &sa); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestPrepareStoreFollowsTheRightsOfTheToken(t *testing.T) {
	requireFullRights(t)
	root, sid := packagedDataRoot(t), ownSID(t)
	store := filepath.Join(root, UserStoresDir, sid, "background")
	unit := filepath.Join(store, "units", "a.service")
	prepare := func(admin bool) {
		t.Helper()
		if err := prepareStore(context.Background(), root, sid, "background", admin); err != nil {
			t.Fatal(err)
		}
		security := storeSecurityFor(sid, admin)
		wantDescriptor(t, store, security.dir)
		if _, err := os.Stat(unit); err == nil {
			wantDescriptor(t, filepath.Dir(unit), security.dir)
			wantDescriptor(t, unit, security.file)
		}
	}
	prepare(false)
	writeTestFile(t, unit, "a")
	prepare(true)
	prepare(false)
	prepare(true)

	// An entry that came in with the account as owner is closed as well.
	setDescriptor(t, unit, "O:"+sid+"D:P(A;;FA;;;"+sid+")(A;;FA;;;SY)(A;;FA;;;BA)S:(ML;;NW;;;HI)")
	prepare(true)
}

// asFilteredSelf runs fn with a copy of the test's token as UAC filters it:
// Administrators only for denying, medium integrity, few privileges.
func asFilteredSelf(t *testing.T, fn func()) {
	t.Helper()
	var self, limited, impersonation windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ASSIGN_PRIMARY, &self); err != nil {
		t.Fatal(err)
	}
	defer self.Close()
	const luaToken = 0x4
	create := windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateRestrictedToken")
	if ok, _, err := create.Call(uintptr(self), luaToken, 0, 0, 0, 0, 0, 0, uintptr(unsafe.Pointer(&limited))); ok == 0 {
		t.Fatalf("CreateRestrictedToken: %v", err)
	}
	defer limited.Close()
	if err := windows.DuplicateTokenEx(limited, windows.TOKEN_ALL_ACCESS, nil, windows.SecurityImpersonation, windows.TokenImpersonation, &impersonation); err != nil {
		t.Fatal(err)
	}
	defer impersonation.Close()
	medium, err := windows.CreateWellKnownSid(windows.WinMediumLabelSid)
	if err != nil {
		t.Fatal(err)
	}
	label := windows.Tokenmandatorylabel{Label: windows.SIDAndAttributes{Sid: medium, Attributes: windows.SE_GROUP_INTEGRITY}}
	if err := windows.SetTokenInformation(impersonation, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&label)), label.Size()); err != nil {
		t.Fatal(err)
	}
	if admin, err := tokenHasFullRights(&UserToken{native: winToken(impersonation)}); err != nil || admin {
		t.Fatalf("the filtered token still has Administrators enabled: %v", err)
	}
	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()
	if err := windows.SetThreadToken(nil, impersonation); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := windows.RevertToSelf(); err != nil {
			panic(err) // the thread must not go on with the wrong token
		}
	}()
	fn()
}

func TestLimitedProcessCannotChangeAProtectedStore(t *testing.T) {
	requireFullRights(t)
	root, sid := packagedDataRoot(t), ownSID(t)
	store := filepath.Join(root, UserStoresDir, sid, "background")
	unit := filepath.Join(store, "units", "a.service")
	elsewhere := t.TempDir()
	if err := prepareStore(context.Background(), root, sid, "background", true); err != nil {
		t.Fatal(err)
	}
	// One file as the manager writes it, and one that belongs to the account.
	writeTestFile(t, unit, "a")
	owned := filepath.Join(store, "units", "owned.service")
	writeTestFile(t, owned, "a")
	setDescriptor(t, owned, "O:"+sid+"D:P(A;;FA;;;SY)(A;;FA;;;BA)S:(ML;;NW;;;HI)")

	everyone, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := everyone.DACL()
	if err != nil {
		t.Fatal(err)
	}
	attempts := map[string]func() error{}
	for _, path := range []string{root, filepath.Join(root, UserStoresDir), filepath.Dir(store), store, filepath.Dir(unit), unit, owned} {
		attempts["re-permission "+path] = func() error {
			return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
		}
		if path != root { // its parent is the test's own directory
			attempts["rename "+path] = func() error { return os.Rename(path, path+".moved") }
			attempts["move out "+path] = func() error { return os.Rename(path, filepath.Join(elsewhere, "moved")) }
		}
	}
	for _, path := range []string{unit, owned} {
		attempts["write "+path] = func() error {
			f, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err == nil {
				f.Close()
			}
			return err
		}
		attempts["delete "+path] = func() error { return os.Remove(path) }
	}
	for _, dir := range []string{store, filepath.Dir(unit)} {
		attempts["create in "+dir] = func() error { return os.WriteFile(filepath.Join(dir, "new.service"), nil, 0o644) }
	}

	asFilteredSelf(t, func() {
		// The same calls work where the account may write.
		own := filepath.Join(elsewhere, "own.service")
		if err := errors.Join(os.WriteFile(own, nil, 0o644), os.Remove(own)); err != nil {
			t.Errorf("the filtered token cannot write to its own directory: %v", err)
		}
		for name, attempt := range attempts {
			if err := attempt(); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				t.Errorf("%s: %v, want access denied", name, err)
			}
		}
	})
}

func TestTokenRightsAreThoseThatAreEnabled(t *testing.T) {
	admin, err := tokenHasFullRights(testUserToken(t))
	if elevated := windows.GetCurrentProcessToken().IsElevated(); err != nil || admin != elevated {
		t.Fatalf("Administrators enabled %t in a process with elevation %t: %v", admin, elevated, err)
	}
	if _, err := tokenHasFullRights(&UserToken{}); !errors.Is(err, ErrNoUserToken) {
		t.Fatalf("no token: %v", err)
	}
}

func TestCopyUnitsRefusesWhatItCannotRead(t *testing.T) {
	source := t.TempDir()
	unit := filepath.Join(source, "units", "a.service")
	writeTestFile(t, unit, "a")
	setDescriptor(t, unit, "O:"+ownSID(t)+"D:P(D;;FR;;;WD)(A;;FA;;;WD)")
	if err := copyUnits(source, t.TempDir()); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Errorf("unreadable unit: %v", err)
	}
	// Junctions need no privilege, unlike symbolic links.
	source = t.TempDir()
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(outside, "a.service"), "a")
	makeAdmissionJunction(t, filepath.Join(source, "units"), outside)
	if err := copyUnits(source, t.TempDir()); err == nil || !strings.Contains(err.Error(), "reparse point") {
		t.Errorf("units behind a junction: %v", err)
	}
}
