// Package userlevel is the state of an account's levels as the service
// publishes it and callers read it: the state files, and the dial of a level's
// manager with one clear outcome when it is not there.
package userlevel

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
)

const (
	dirName         = "levels"
	serviceFileName = "service.json"
	tempSuffix      = ".tmp"
	maxStateBytes   = 64 << 10
)

// Dir is the directory of the state files in the data root baseDir.
func Dir(baseDir string) string { return filepath.Join(baseDir, dirName) }

var sidPattern = regexp.MustCompile(`^S-1-(0|[1-9][0-9]*)(-(0|[1-9][0-9]*))+$`)

// ValidSID accepts a SID only as Windows writes it. Any other spelling of an
// account would name a file and a pipe that nobody has.
func ValidSID(sid string) bool {
	if !sidPattern.MatchString(sid) {
		return false
	}
	parts := strings.Split(sid, "-")[2:]
	if _, err := strconv.ParseUint(parts[0], 10, 32); err != nil {
		return false // Windows writes a larger authority in hexadecimal
	}
	for _, part := range parts[1:] {
		if _, err := strconv.ParseUint(part, 10, 32); err != nil {
			return false
		}
	}
	return len(parts) <= 16 // the authority and 15 subauthorities
}

var states = []string{
	protocol.LevelStateRunning, protocol.LevelStateStarting, protocol.LevelStateStopping, protocol.LevelStateWaiting,
	protocol.LevelStateNotSignedIn, protocol.LevelStateNotAllowed, protocol.LevelStateUnavailable,
}

// checkLevels accepts a known state for every level and nothing else.
func checkLevels(levels map[protocol.Level]protocol.LevelStatus) error {
	if len(levels) != len(protocol.Levels) {
		return fmt.Errorf("%d levels, want %d", len(levels), len(protocol.Levels))
	}
	for _, level := range protocol.Levels {
		if state := levels[level].State; !slices.Contains(states, state) {
			return fmt.Errorf("level %s has state %q", level, state)
		}
	}
	return nil
}

// Store writes the state files. The service is its only user: SYSTEM and
// Administrators can write the files, an account and administrators can read
// the account's own, and every signed-in user can read service.json.
//
// A start of the service calls Clean, then WriteAccount for each account, then
// WriteService. An error of one file concerns that file only; the caller logs
// it and writes again at its next check. A reader that holds a file open
// without sharing it can keep that file from being replaced.
type Store struct {
	mu     sync.Mutex
	dir    string
	owner  string // SDDL name of the owner of the files; tests differ
	create func(path, sddl string) (*os.File, error)
}

// NewStore makes the directory of the state files in the data root baseDir,
// which must exist. A directory that is there already keeps its protection:
// servicing.CheckDataDirs is the check on that.
func NewStore(baseDir string) (*Store, error) {
	s := &Store{dir: Dir(baseDir), owner: "BA", create: createFile}
	return s, s.makeDir()
}

func (s *Store) makeDir() error {
	err := createDir(s.dir, "O:"+s.owner+"D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	if !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := os.Lstat(s.dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", s.dir)
	}
	return nil
}

// Clean removes what an earlier service left: service.json first, so that no
// moment has it beside an incomplete set of account files.
func (s *Store) Clean() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	errs := []error{s.remove(serviceFileName)}
	entries, err := os.ReadDir(s.dir)
	errs = append(errs, err)
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() && (strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".json"+tempSuffix)) {
			errs = append(errs, s.remove(name))
		}
	}
	return errors.Join(errs...)
}

// WriteAccount replaces the file of the account sid. levels has every level.
func (s *Store) WriteAccount(sid string, levels map[protocol.Level]protocol.LevelStatus) error {
	if !ValidSID(sid) {
		return fmt.Errorf("levels of an account: invalid SID %q", sid)
	}
	if err := checkLevels(levels); err != nil {
		return fmt.Errorf("levels of %s: %w", sid, err)
	}
	return s.write(sid+".json", sid, protocol.AccountLevels{SID: sid, Written: time.Now(), Levels: levels})
}

// RemoveAccount removes the file of an account that has no grant and no
// instance any more. Callers then see its levels as not allowed.
func (s *Store) RemoveAccount(sid string) error {
	if !ValidSID(sid) {
		return fmt.Errorf("levels of an account: invalid SID %q", sid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.remove(sid + ".json")
}

// WriteService replaces service.json. With the process ID of the running
// service in it, it tells callers that the account files are complete.
func (s *Store) WriteService(service protocol.ServiceLevels) error {
	if err := checkService(service); err != nil {
		return err
	}
	return s.write(serviceFileName, "AU", service)
}

func checkService(service protocol.ServiceLevels) error {
	if service.PID <= 0 {
		return fmt.Errorf("service process ID %d", service.PID)
	}
	switch service.SessionAdmission {
	case protocol.SessionAdmissionExplicit, protocol.SessionAdmissionUnitFiles:
		return nil
	}
	return fmt.Errorf("unknown session admission %q", service.SessionAdmission)
}

func (s *Store) write(name, reader string, content any) error {
	data, err := json.MarshalIndent(content, "", "  ")
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path := filepath.Join(s.dir, name)
	temp := path + tempSuffix
	if err := s.remove(name + tempSuffix); err != nil {
		return err
	}
	f, err := s.create(temp, "O:"+s.owner+"D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FR;;;"+reader+")")
	if err != nil {
		return err
	}
	_, err = f.Write(append(data, '\n'))
	if err := errors.Join(err, f.Close()); err != nil {
		return errors.Join(err, os.Remove(temp))
	}
	if err := patiently(func() error { return os.Rename(temp, path) }); err != nil {
		return errors.Join(err, os.Remove(temp))
	}
	return nil
}

func (s *Store) remove(name string) error {
	err := patiently(func() error { return os.Remove(filepath.Join(s.dir, name)) })
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// patiently repeats a change of a file that a reader has open at that moment.
func patiently(change func() error) error {
	deadline := time.Now().Add(time.Second)
	for {
		err := change()
		if err == nil || errors.Is(err, fs.ErrNotExist) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ReadAccount reads the state file of the account sid in dir, see Dir.
func ReadAccount(dir, sid string) (*protocol.AccountLevels, error) {
	var account protocol.AccountLevels
	name := sid + ".json"
	if err := readState(filepath.Join(dir, name), &account); err != nil {
		return nil, err
	}
	if account.SID != sid {
		return nil, fmt.Errorf("%s names account %q", name, account.SID)
	}
	if err := checkLevels(account.Levels); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return &account, nil
}

func readService(dir string) (*protocol.ServiceLevels, error) {
	var service protocol.ServiceLevels
	if err := readState(filepath.Join(dir, serviceFileName), &service); err != nil {
		return nil, err
	}
	if err := checkService(service); err != nil {
		return nil, fmt.Errorf("%s: %w", serviceFileName, err)
	}
	return &service, nil
}

func readState(path string, content any) error {
	f, err := openShared(path)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxStateBytes))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, content); err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return nil
}
