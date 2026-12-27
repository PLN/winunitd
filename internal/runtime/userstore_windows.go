package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Who may use a store in the data root is decided by the rights of the manager
// that runs from it:
//
//   - A manager with Administrators enabled: SYSTEM and Administrators, with
//     the high label. A limited process of the same administrator can then
//     change nothing in it, not even where it is the owner of a file.
//   - Another account's manager: that account too, at the medium label.
//
// The directories above, users and users\<SID>, belong to SYSTEM and
// Administrators in both cases, so nobody else can move a store away and put
// another in its place.
//
// The second kind of account can change its store while SYSTEM works on it.
// Every entry is therefore opened relative to the handle of its directory,
// without following a reparse point, and checked and set on its own handle.

const (
	storeParentSDDL = "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"

	maxStoreDepth   = 16
	maxStoreEntries = 100_000

	storeSetAccess = windows.WRITE_DAC | windows.WRITE_OWNER
)

// storeSecurity is the protection of one store.
type storeSecurity struct {
	dir, file string // the descriptors of directories and files
	// interim is the store directory's descriptor while the entries are being
	// set: it differs from dir, so that an interrupted change is made again.
	interim string
	owners  []string // who may own an entry
	// foreign, when set, is an owner whose entries make the tree be set again,
	// and label is the label without which an entry does.
	foreign, label string
}

func storeSecurityFor(sid string, admin bool) storeSecurity {
	owners := []string{localSystemSID, administratorsSID, sid}
	if admin {
		return storeSecurity{
			dir:     storeParentSDDL + "S:(ML;OICI;NW;;;HI)",
			file:    "O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)S:(ML;;NW;;;HI)",
			interim: storeParentSDDL + "S:(ML;OICI;NWNR;;;HI)",
			owners:  owners, foreign: sid, label: "HI",
		}
	}
	return storeSecurity{
		dir:     storeParentSDDL + "(A;OICI;FA;;;" + sid + ")S:(ML;OICI;NW;;;ME)",
		file:    "O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + sid + ")S:(ML;;NW;;;ME)",
		interim: storeParentSDDL + "S:(ML;OICI;NW;;;ME)",
		owners:  owners,
	}
}

const administratorsSID = "S-1-5-32-544"

// tokenHasFullRights reports whether the token has Administrators enabled, not
// only for denying.
func tokenHasFullRights(t *UserToken) (bool, error) {
	tok, ok := nativeToken(t)
	if !ok {
		return false, ErrNoUserToken
	}
	groups, err := tok.GetTokenGroups()
	if err != nil {
		return false, err
	}
	for _, g := range groups.AllGroups() {
		if g.Sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
			return g.Attributes&windows.SE_GROUP_ENABLED != 0 && g.Attributes&windows.SE_GROUP_USE_FOR_DENY_ONLY == 0, nil
		}
	}
	return false, nil
}

// prepareStore makes users\<sid>\<name> under dataRoot a store for a manager
// with (admin) or without Administrators enabled. It creates what is missing.
// Whatever a stranger owns, a reparse point and a file with a second name are
// refused. A store that does not have exactly the wanted protection, because
// the account became or stopped being an administrator, gets it on every entry.
func prepareStore(ctx context.Context, dataRoot, sid, name string, admin bool) error {
	return prepareStoreAs(ctx, dataRoot, sid, name, storeParentSDDL, []string{localSystemSID, administratorsSID}, storeSecurityFor(sid, admin))
}

func prepareStoreAs(ctx context.Context, dataRoot, sid, name, parentSDDL string, parentOwners []string, security storeSecurity) error {
	root, err := openDataRoot(dataRoot)
	if err != nil {
		return err
	}
	defer root.Close()
	users, err := prepareStoreParent(root, UserStoresDir, parentSDDL, parentOwners)
	if err != nil {
		return err
	}
	defer users.Close()
	account, err := prepareStoreParent(users, sid, parentSDDL, parentOwners)
	if err != nil {
		return err
	}
	defer account.Close()
	store, err := openStoreEntry(account, name, windows.FILE_LIST_DIRECTORY|storeSetAccess, security.dir)
	if err != nil {
		return err
	}
	defer store.Close()

	tree := storeTree{ctx: ctx, security: security}
	current, err := checkStoreEntry(store, true, security.owners)
	if err != nil {
		return err
	}
	stale, err := tree.walk(store, 0, false)
	if err != nil {
		return err
	}
	wanted, err := normalDescriptor(security.dir)
	if err != nil {
		return err
	}
	if current == wanted && !stale {
		return nil
	}
	if err := setStoreEntry(store, security.interim); err != nil {
		return err
	}
	tree.entries = 0
	if _, err := tree.walk(store, 0, true); err != nil {
		return err
	}
	if err := setStoreEntry(store, security.dir); err != nil {
		return err
	}
	if current, err = checkStoreEntry(store, true, security.owners); err != nil {
		return err
	}
	if current != wanted {
		return fmt.Errorf("%s has protection %s after it was set to %s", store.Name(), current, wanted)
	}
	return nil
}

type storeTree struct {
	ctx      context.Context
	security storeSecurity
	entries  int
}

// walk checks every entry below dir and, with set, gives it the wanted
// descriptor, a directory before what is in it. stale reports an entry that
// needs that although the store directory itself may be right.
func (t *storeTree) walk(dir *os.File, depth int, set bool) (stale bool, err error) {
	if depth > maxStoreDepth {
		return false, fmt.Errorf("%s is more than %d directories deep", dir.Name(), maxStoreDepth)
	}
	// The same handle may have been listed before.
	if _, err := dir.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	for {
		entries, err := dir.ReadDir(256)
		for _, e := range entries {
			if t.entries++; t.entries > maxStoreEntries {
				return false, fmt.Errorf("%s: the store has more than %d entries", dir.Name(), maxStoreEntries)
			}
			if err := t.ctx.Err(); err != nil {
				return false, err
			}
			entryStale, err := t.visit(dir, e, depth, set)
			if err != nil {
				return false, err
			}
			stale = stale || entryStale
		}
		if errors.Is(err, io.EOF) {
			return stale, nil
		}
		if err != nil {
			return false, err
		}
	}
}

func (t *storeTree) visit(dir *os.File, e os.DirEntry, depth int, set bool) (stale bool, err error) {
	var access uint32
	descriptor := t.security.file
	if e.IsDir() {
		access |= windows.FILE_LIST_DIRECTORY
		descriptor = t.security.dir
	}
	if set {
		access |= storeSetAccess
	}
	f, err := openStoreEntry(dir, e.Name(), access, "")
	if err != nil {
		return false, err
	}
	defer f.Close()
	current, err := checkStoreEntry(f, e.IsDir(), t.security.owners)
	if err != nil {
		return false, err
	}
	stale = t.security.foreign != "" && strings.HasPrefix(current, "O:"+t.security.foreign+"D:") ||
		t.security.label != "" && !strings.Contains(current, ";NW;;;"+t.security.label+")")
	if set {
		if err := setStoreEntry(f, descriptor); err != nil {
			return false, err
		}
	}
	if !e.IsDir() {
		return stale, nil
	}
	below, err := t.walk(f, depth+1, set)
	return stale || below, err
}

// openDataRoot opens the data root itself. The service has checked its owner
// and access list, and those of users, before it admits any work.
func openDataRoot(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES|windows.FILE_TRAVERSE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(h), path)
	if err := checkEntryKind(f, true); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// prepareStoreParent opens or creates a directory above the stores and gives
// it the wanted descriptor. Entries in it are not changed.
func prepareStoreParent(parent *os.File, name, sddl string, owners []string) (*os.File, error) {
	f, err := openStoreEntry(parent, name, storeSetAccess|windows.FILE_TRAVERSE, sddl)
	if err != nil {
		return nil, err
	}
	current, err := checkStoreEntry(f, true, owners)
	if err == nil {
		var wanted string
		if wanted, err = normalDescriptor(sddl); err == nil && current != wanted {
			err = setStoreEntry(f, sddl)
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// openStoreEntry opens the entry name of the directory dir itself, never what
// a reparse point leads to. With a descriptor it is a directory, and created
// when it does not exist.
func openStoreEntry(dir *os.File, name string, access uint32, sddl string) (*os.File, error) {
	path := filepath.Join(dir.Name(), name)
	object, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	attributes := windows.OBJECT_ATTRIBUTES{
		RootDirectory: windows.Handle(dir.Fd()),
		ObjectName:    object,
		Attributes:    windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
	}
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	disposition := uint32(windows.FILE_OPEN)
	options := uint32(windows.FILE_SYNCHRONOUS_IO_NONALERT | windows.FILE_OPEN_REPARSE_POINT)
	if sddl != "" {
		if attributes.SecurityDescriptor, err = windows.SecurityDescriptorFromString(sddl); err != nil {
			return nil, err
		}
		disposition = windows.FILE_OPEN_IF
		options |= windows.FILE_DIRECTORY_FILE
	}
	var h windows.Handle
	err = windows.NtCreateFile(&h, access|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		&attributes, &windows.IO_STATUS_BLOCK{}, nil, windows.FILE_ATTRIBUTE_NORMAL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, disposition, options, 0, 0)
	if err != nil {
		var status windows.NTStatus
		if errors.As(err, &status) {
			err = status.Errno()
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

func checkEntryKind(f *os.File, dir bool) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return &os.PathError{Op: "query", Path: f.Name(), Err: err}
	}
	switch {
	case info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0:
		return fmt.Errorf("%s is a reparse point", f.Name())
	case dir && info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0:
		return fmt.Errorf("%s is not a directory", f.Name())
	case !dir && info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0:
		return fmt.Errorf("%s became a directory", f.Name())
	case !dir && info.NumberOfLinks > 1:
		// The other name may be a file anywhere on the volume, and setting the
		// protection here would set it there.
		return fmt.Errorf("%s is a hard link to a file with another name", f.Name())
	}
	return nil
}

// checkStoreEntry checks what f is and who owns it, and returns its owner,
// access list and label in the form of normalDescriptor.
func checkStoreEntry(f *os.File, dir bool, owners []string) (string, error) {
	if err := checkEntryKind(f, dir); err != nil {
		return "", err
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.LABEL_SECURITY_INFORMATION)
	if err != nil {
		return "", &os.PathError{Op: "read security of", Path: f.Name(), Err: err}
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return "", &os.PathError{Op: "read owner of", Path: f.Name(), Err: err}
	}
	sid := owner.String()
	for _, trusted := range owners {
		if sid == trusted {
			return normalText(sid, sd), nil
		}
	}
	return "", fmt.Errorf("%s is owned by %s", f.Name(), sid)
}

func setStoreEntry(f *os.File, sddl string) error {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	info := windows.SECURITY_INFORMATION(windows.OWNER_SECURITY_INFORMATION | windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION)
	if strings.Contains(sddl, "(ML;") {
		info |= windows.LABEL_SECURITY_INFORMATION
	}
	// Unlike SetSecurityInfo, this changes only the object of the handle and
	// does not go through a directory's entries by name.
	if err := windows.SetKernelObjectSecurity(windows.Handle(f.Fd()), info, sd); err != nil {
		return &os.PathError{Op: "protect", Path: f.Name(), Err: err}
	}
	return nil
}

// Windows keeps or drops the auto-inherit flags depending on how a descriptor
// was set. They say nothing about who has access.
var autoInheritFlags = regexp.MustCompile(`([DS]:P?)(?:AR|AI)+`)

func normalText(owner string, sd *windows.SECURITY_DESCRIPTOR) string {
	text := autoInheritFlags.ReplaceAllString(sd.String(), "$1")
	if i := strings.Index(text, "D:"); i >= 0 {
		text = text[i:]
	}
	return "O:" + owner + strings.TrimSuffix(text, "S:")
}

func normalDescriptor(sddl string) (string, error) {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return "", err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return "", err
	}
	return normalText(owner.String(), sd), nil
}

// moveEntry renames within a directory, and replaces only when asked to. A
// virus scanner can hold a new file open for a moment.
func moveEntry(from, to string, replace bool) error {
	fromp, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	top, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	flags := uint32(windows.MOVEFILE_WRITE_THROUGH)
	if replace {
		flags |= windows.MOVEFILE_REPLACE_EXISTING
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := windows.MoveFileEx(fromp, top, flags)
		if err == nil {
			return nil
		}
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) || time.Now().After(deadline) {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// openSource opens path itself for reading, never what a reparse point leads to.
func openSource(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(h), path)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		f.Close()
		return nil, &os.PathError{Op: "query", Path: path, Err: err}
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		f.Close()
		return nil, fmt.Errorf("%s is a reparse point", path)
	}
	return f, nil
}

var procGetProfileType = windows.NewLazySystemDLL("userenv.dll").NewProc("GetProfileType")

// requireOwnProfile refuses the empty temporary profile that Windows gives a
// user whose own profile it could not load.
func requireOwnProfile() error {
	const temporary = 1 // PT_TEMPORARY
	var flags uint32
	if ok, _, err := procGetProfileType.Call(uintptr(unsafe.Pointer(&flags))); ok == 0 {
		return fmt.Errorf("profile type: %w", err)
	}
	if flags&temporary != 0 {
		return errors.New("Windows did not load the account's profile but a temporary one")
	}
	return nil
}
