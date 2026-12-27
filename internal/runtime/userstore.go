package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
)

const (
	// UserStoresDir holds <SID>\<level> in the data root: the base directories
	// of the background and session-admin managers.
	UserStoresDir = "users"
	// UpgradeListName is the file in the data root that names the accounts that
	// lingered when a release with levels first ran.
	UpgradeListName = "levels-upgrade.json"

	// setAsideName is the record in the data root of a SetUserStoresAside that
	// has not finished. It holds the suffix.
	setAsideName    = "levels-set-aside"
	copyStagingName = "background.copying"
	// The session manager of an account on the upgrade list has a directory of
	// its own: its earlier units now belong to the background level.
	profileStoreName       = "winunitd"
	listedProfileStoreName = "winunitd-session"

	storeCopyLimit      = 2 * time.Minute
	maxUpgradeListBytes = 1 << 20
	maxCopyErrorBytes   = 4096
)

// errNoUpgradeList means that there is no upgrade list yet and that it could not
// be made: the linger records could not be listed, or the file not written.
var errNoUpgradeList = errors.New("the first list could not be made")

// StoreRefusedError says why a level's manager has no base directory it may
// use, and so may not be started.
type StoreRefusedError struct {
	SID   string
	Level protocol.Level
	Err   error
}

func (e *StoreRefusedError) Error() string {
	return fmt.Sprintf("store of %s (%s) refused: %v", e.SID, e.Level, e.Err)
}

func (e *StoreRefusedError) Unwrap() error { return e.Err }

// UserStoresConfig configures the base directories of user managers.
type UserStoresConfig struct {
	DataRoot string // also holds the linger records, in linger\<SID>
	Exe      string // the manager binary, for the one-time copy
	Daemon   *DaemonJob
	Start    UserManagerLauncher // nil uses StartUserManager
	Logf     func(string, ...any)
}

// UserStores gives each user manager its base directory. The service has one,
// and is the only writer of the upgrade list.
type UserStores struct {
	cfg UserStoresConfig
	// Tests replace these: the first two need an elevated process.
	fullRights func(*UserToken) (bool, error)
	prepareDir func(ctx context.Context, dataRoot, sid, name string, admin bool) error
	readDir    func(string) ([]os.DirEntry, error)

	mu       sync.Mutex
	list     *upgradeList
	accounts map[string]*storeAccount
}

// storeAccount serializes the work on one account's stores.
type storeAccount struct {
	mu sync.Mutex
	// copying is a copy run whose end could not be confirmed. Nothing is
	// copied for the account until it is.
	copying UserManagerProc
}

// upgradeList is the content of UpgradeListName. It is kept for good.
type upgradeList struct {
	Written time.Time              `json:"written"`
	Users   map[string]upgradeUser `json:"users"`
}

type upgradeUser struct {
	Copied *time.Time `json:"copied,omitempty"` // when the units were copied
}

// NewUserStores returns the stores under cfg.DataRoot without touching them.
func NewUserStores(cfg UserStoresConfig) *UserStores {
	if cfg.Start == nil {
		cfg.Start = StartUserManager
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	return &UserStores{
		cfg: cfg, fullRights: tokenHasFullRights, prepareDir: prepareStore, readDir: os.ReadDir,
		accounts: make(map[string]*storeAccount),
	}
}

// LoadUpgradeList reads the upgrade list. The first time it writes it, from
// the names of the linger records, so that an account whose record is broken is
// on it too. When they cannot be listed it writes nothing.
// The service calls it at its start, before a linger record can change, so
// that linger enabled later copies nothing. Prepare repeats a failed call.
func (s *UserStores) LoadUpgradeList() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.list != nil {
		return nil
	}
	if err := finishSetAside(s.cfg.DataRoot); err != nil {
		return err
	}
	list, err := readUpgradeList(s.listPath())
	if errors.Is(err, fs.ErrNotExist) {
		records, err := s.readDir(s.lingerDir())
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("upgrade list: %w: %w", errNoUpgradeList, err)
		}
		list = &upgradeList{Written: time.Now(), Users: make(map[string]upgradeUser, len(records))}
		for _, record := range records {
			if protocol.ValidSID(record.Name()) {
				list.Users[record.Name()] = upgradeUser{}
			}
		}
		if err := writeUpgradeList(s.listPath(), list); err != nil {
			return fmt.Errorf("upgrade list: %w: %w", errNoUpgradeList, err)
		}
	} else if err != nil {
		return fmt.Errorf("upgrade list: %w", err)
	}
	s.list = list
	return nil
}

func (s *UserStores) listPath() string {
	return filepath.Join(s.cfg.DataRoot, UpgradeListName)
}

func (s *UserStores) lingerDir() string {
	return filepath.Join(s.cfg.DataRoot, "linger")
}

func readUpgradeList(path string) (*upgradeList, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxUpgradeListBytes {
		return nil, fmt.Errorf("%s is not a regular file of at most %d bytes", path, maxUpgradeListBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var list upgradeList
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if list.Users == nil {
		return nil, fmt.Errorf("%s names no users object", path)
	}
	for sid := range list.Users {
		if !protocol.ValidSID(sid) {
			return nil, fmt.Errorf("%s: invalid SID %q", path, sid)
		}
	}
	return &list, nil
}

func writeUpgradeList(path string, list *upgradeList) error {
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return writeWhole(path, append(data, '\n'))
}

// writeWhole replaces the file at path by one that is complete and on disk.
func writeWhole(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".levels-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return moveEntry(f.Name(), path, true)
}

// listed reports whether sid lingered at the upgrade, and whether its units
// were copied since.
func (s *UserStores) listed(sid string) (listed, copied bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	user, ok := s.list.Users[sid]
	return ok, user.Copied != nil
}

func (s *UserStores) markCopied(sid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	next := &upgradeList{Written: s.list.Written, Users: make(map[string]upgradeUser, len(s.list.Users))}
	for other, user := range s.list.Users {
		next.Users[other] = user
	}
	next.Users[sid] = upgradeUser{Copied: &now}
	if err := writeUpgradeList(s.listPath(), next); err != nil {
		return fmt.Errorf("mark the units as copied: %w", err)
	}
	s.list = next
	return nil
}

// Prepare returns the base directory for one start of sid's manager at level,
// ready for use. tok is the token of that start; its rights decide who may
// write to a store in the data root. The first background start of an account
// on the upgrade list copies its units first, which runs a process with tok
// and can take up to storeCopyLimit. Every error is a *StoreRefusedError.
func (s *UserStores) Prepare(ctx context.Context, sid string, level protocol.Level, tok *UserToken) (string, error) {
	dir, err := s.prepare(ctx, sid, level, tok)
	if err != nil {
		return "", &StoreRefusedError{SID: sid, Level: level, Err: err}
	}
	return dir, nil
}

func (s *UserStores) prepare(ctx context.Context, sid string, level protocol.Level, tok *UserToken) (string, error) {
	if !protocol.ValidSID(sid) {
		return "", errors.New("invalid SID")
	}
	if tok == nil || !strings.EqualFold(tok.Info.SID, sid) {
		return "", errors.New("the token is not the account's")
	}
	if level == protocol.LevelSession {
		if tok.Info.LocalAppData == "" {
			return "", errors.New("the account has no local application data directory")
		}
		name, err := s.profileStore(sid)
		if err != nil {
			return "", err
		}
		return filepath.Join(tok.Info.LocalAppData, name), nil
	}
	if level != protocol.LevelBackground && level != protocol.LevelSessionAdmin {
		return "", errors.New("unknown level")
	}
	admin, err := s.fullRights(tok)
	if err != nil {
		return "", fmt.Errorf("rights of the token: %w", err)
	}
	if level == protocol.LevelSessionAdmin && !admin {
		return "", errors.New("the token does not have Administrators enabled")
	}
	account := s.account(sid)
	account.mu.Lock()
	defer account.mu.Unlock()
	if err := s.finishSetAside(); err != nil {
		return "", err
	}
	if level == protocol.LevelBackground {
		if err := s.copyOnce(ctx, account, sid, tok, admin); err != nil {
			return "", err
		}
	}
	if err := s.prepareDir(ctx, s.cfg.DataRoot, sid, string(level), admin); err != nil {
		return "", err
	}
	return filepath.Join(s.cfg.DataRoot, UserStoresDir, sid, string(level)), nil
}

func (s *UserStores) account(sid string) *storeAccount {
	s.mu.Lock()
	defer s.mu.Unlock()
	account := s.accounts[sid]
	if account == nil {
		account = &storeAccount{}
		s.accounts[sid] = account
	}
	return account
}

// profileStore names the session manager's directory in the local application
// data. While the first upgrade list cannot be made, an account that has no
// linger record is taken not to belong on it. Any other failure may hide that
// the account is on the list, and is an error.
func (s *UserStores) profileStore(sid string) (string, error) {
	if err := s.LoadUpgradeList(); err != nil {
		if errors.Is(err, errNoUpgradeList) {
			if _, statErr := os.Lstat(filepath.Join(s.lingerDir(), sid)); errors.Is(statErr, fs.ErrNotExist) {
				return profileStoreName, nil
			}
		}
		return "", err
	}
	if listed, _ := s.listed(sid); listed {
		return listedProfileStoreName, nil
	}
	return profileStoreName, nil
}

// UnitFilesPresent reports whether the user has unit files for the session
// level. It is UserUnitFilesPresent for the directory that Prepare returns.
func (s *UserStores) UnitFilesPresent(user *UserToken) (bool, error) {
	if user == nil {
		return false, ErrNoUserToken
	}
	name, err := s.profileStore(user.Info.SID)
	if err != nil {
		return false, err
	}
	return userUnitFilesIn(user, name)
}

// copyOnce copies the units of an account on the upgrade list into its new
// background store. They appear there in one rename, so a copy that was cut
// short is made again, and one that was renamed never is.
func (s *UserStores) copyOnce(ctx context.Context, account *storeAccount, sid string, tok *UserToken, admin bool) error {
	if err := s.LoadUpgradeList(); err != nil {
		return err
	}
	if listed, copied := s.listed(sid); !listed || copied {
		return nil
	}
	stores := filepath.Join(s.cfg.DataRoot, UserStoresDir, sid)
	store := filepath.Join(stores, string(protocol.LevelBackground))
	_, err := os.Lstat(store)
	if err == nil {
		return s.markCopied(sid)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if account.copying != nil {
		if err := account.copying.Kill(); err != nil {
			return fmt.Errorf("an earlier copy run has not ended: %w", err)
		}
		account.copying = nil
	}
	if err := s.removeStaging(sid); err != nil {
		return fmt.Errorf("remove the unfinished copy: %w", err)
	}
	if err := s.prepareDir(ctx, s.cfg.DataRoot, sid, copyStagingName, admin); err != nil {
		return err
	}
	staging := filepath.Join(stores, copyStagingName)
	if err := s.runCopy(ctx, account, sid, tok, staging); err != nil {
		if reason := s.copyError(sid); reason != "" {
			err = fmt.Errorf("%s (%w)", reason, err)
		}
		return fmt.Errorf("copy of the units: %w", err)
	}
	// The account's process wrote the files: check them before they are a store.
	if err := s.prepareDir(ctx, s.cfg.DataRoot, sid, copyStagingName, admin); err != nil {
		return err
	}
	if err := moveEntry(staging, store, false); err != nil {
		return fmt.Errorf("publish the copied units: %w", err)
	}
	s.cfg.Logf("copied the units of %s to %s; the originals stay in the profile", sid, store)
	return s.markCopied(sid)
}

// runCopy runs the manager binary once as the account, with the profile
// loaded, and confirms that everything it started has ended.
func (s *UserStores) runCopy(ctx context.Context, account *storeAccount, sid string, tok *UserToken, staging string) error {
	ctx, cancel := context.WithTimeout(ctx, storeCopyLimit)
	defer cancel()
	proc, err := s.cfg.Start(UserManagerSpec{
		SID: sid, Token: tok, Exe: s.cfg.Exe, ExtraArgs: []string{storeCopyFlag, staging},
		Daemon: s.cfg.Daemon, LoadProfile: true,
	})
	if proc == nil {
		if err == nil {
			err = errors.New("no process")
		}
		return fmt.Errorf("start: %w", err)
	}
	if err == nil {
		err = proc.Wait(ctx)
	}
	if killErr := proc.Kill(); killErr != nil {
		account.copying = proc
		err = errors.Join(err, fmt.Errorf("end of the copy run: %w", killErr))
	}
	return err
}

// The account may write to its staging directory, so the service reaches into
// it only through os.Root, which no link leads out of the data root.
func (s *UserStores) removeStaging(sid string) error {
	root, err := os.OpenRoot(s.cfg.DataRoot)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.RemoveAll(filepath.Join(UserStoresDir, sid, copyStagingName))
}

// copyError is what the copy run said about its failure. The process has no
// output that reaches the service.
func (s *UserStores) copyError(sid string) string {
	root, err := os.OpenRoot(s.cfg.DataRoot)
	if err != nil {
		return ""
	}
	defer root.Close()
	path := filepath.Join(UserStoresDir, sid, copyStagingName, copyErrorName)
	info, err := root.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxCopyErrorBytes {
		return ""
	}
	data, err := root.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// SetUserStoresAside renames the upgrade list and the stores in the data root,
// adding suffix. A failed installation calls it, with the service stopped, when
// it returns to a release without levels: that one goes on with the units in
// the profiles, and a later upgrade then copies them afresh. When it is cut
// short, UserStores finishes it before it uses a list or a store.
func SetUserStoresAside(dataRoot, suffix string) error {
	if err := finishSetAside(dataRoot); err != nil { // an earlier one
		return err
	}
	for _, name := range []string{UpgradeListName, UserStoresDir} {
		if _, err := os.Lstat(filepath.Join(dataRoot, name)); err == nil {
			if err := writeWhole(filepath.Join(dataRoot, setAsideName), []byte(suffix)); err != nil {
				return err
			}
			return finishSetAside(dataRoot)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (s *UserStores) finishSetAside() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return finishSetAside(s.cfg.DataRoot)
}

// finishSetAside does what is left of a recorded SetUserStoresAside.
func finishSetAside(dataRoot string) error {
	record := filepath.Join(dataRoot, setAsideName)
	data, err := os.ReadFile(record)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	suffix := string(data)
	if suffix == "" || filepath.Base(suffix) != suffix {
		return fmt.Errorf("%s: invalid suffix %q", record, suffix)
	}
	for _, name := range []string{UpgradeListName, UserStoresDir} {
		path := filepath.Join(dataRoot, name)
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := moveEntry(path, path+"."+suffix, false); err != nil {
			return fmt.Errorf("set aside after a rollback: %w", err)
		}
	}
	return os.Remove(record)
}
