package manager

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/version"
)

const maxLevelReasonBytes = 1024

// LevelFiles are the state files that callers of a level read: userlevel.Store.
type LevelFiles interface {
	Clean() error
	WriteAccount(sid string, levels map[protocol.Level]protocol.LevelStatus) error
	RemoveAccount(sid string) error
	WriteService(protocol.ServiceLevels) error
}

// levelFiles is what the host knows about the files on disk. Its lock is held
// during writes and is taken before the host's, never after it.
type levelFiles struct {
	mu      sync.Mutex
	store   LevelFiles
	cleaned bool
	written map[string]map[protocol.Level]protocol.LevelStatus
	service string // the admission mode in service.json; empty until it is written
	logged  string // the last failure, to log it once
}

// errStateNotWritten refuses a launch. Callers take the file's word for it that
// an instance has ended, so a manager must not run while its account's file names
// an older one or none.
var errStateNotWritten = errors.New("the state file of the account cannot be written")

// levelsChangedLocked follows every change of a grant, a sign-in or an instance,
// and every periodic pass, which repeats writes that failed. The files are
// written outside the lock by one worker, and nothing waits for it. Caller holds
// h.mu.
func (h *UserHost) levelsChangedLocked() {
	h.markOldNamesLocked()
	if !h.publishing {
		return
	}
	h.filesStale = true
	if h.filesWriting {
		return
	}
	h.filesWriting = true
	go func() {
		for {
			h.mu.Lock()
			if !h.filesStale {
				h.filesWriting = false
				h.mu.Unlock()
				return
			}
			h.filesStale = false
			h.mu.Unlock()
			h.publishLevels()
		}
	}()
}

// publishLevels writes what changed since the last write.
func (h *UserHost) publishLevels() {
	h.files.mu.Lock()
	defer h.files.mu.Unlock()
	message := waitFailMessage(h.publishLevelsLocked())
	if message != "" && message != h.files.logged {
		h.cfg.Logf("state files of user levels: %s", message)
	}
	h.files.logged = message
}

// publishLevelsLocked writes service.json only when all files of an earlier
// service are gone and every account's file is written: with it, callers rely on
// the others. When unit files decide, that includes the accounts that are signed
// in, so every session must have been looked at. Caller holds h.files.mu.
func (h *UserHost) publishLevelsLocked() error {
	f := &h.files
	if err := h.openLevelFilesLocked(); err != nil {
		return err
	}
	var failed []error
	if !f.cleaned {
		err := f.store.Clean()
		failed = append(failed, err)
		f.cleaned = err == nil
		clear(f.written) // whatever it did remove
	}
	h.mu.Lock()
	accounts, mode, closed := h.levelAccountsLocked(), h.admission.Mode, h.closed
	signInsMissing := mode == protocol.SessionAdmissionUnitFiles && !h.sessionsKnown
	if closed {
		// The sign-ins are forgotten, but maintenance leaves the service running:
		// an account that is no longer in the view gets a last state.
		for sid := range f.written {
			if accounts[sid] == nil {
				accounts[sid] = h.accountLevelsLocked(sid)
			}
		}
	}
	h.mu.Unlock()
	for _, sid := range slices.Sorted(maps.Keys(accounts)) {
		failed = append(failed, f.write(sid, accounts[sid]))
	}
	if closed {
		return errors.Join(failed...)
	}
	for _, sid := range slices.Sorted(maps.Keys(f.written)) {
		if accounts[sid] != nil {
			continue
		}
		err := f.store.RemoveAccount(sid)
		if err == nil {
			delete(f.written, sid)
		}
		failed = append(failed, err)
	}
	if err := errors.Join(failed...); err != nil || f.service == mode || signInsMissing {
		return err
	}
	if err := f.store.WriteService(protocol.ServiceLevels{Version: version.Build().Version, PID: os.Getpid(), Started: h.started, SessionAdmission: mode}); err != nil {
		return err
	}
	f.service = mode
	return nil
}

func (h *UserHost) openLevelFilesLocked() error {
	if h.files.store != nil {
		return nil
	}
	store, err := h.cfg.OpenLevelFiles()
	if err != nil {
		return err
	}
	h.files.store, h.files.written = store, make(map[string]map[protocol.Level]protocol.LevelStatus)
	return nil
}

func (f *levelFiles) write(sid string, levels map[protocol.Level]protocol.LevelStatus) error {
	if reflect.DeepEqual(f.written[sid], levels) {
		return nil
	}
	if err := f.store.WriteAccount(sid, levels); err != nil {
		return err
	}
	f.written[sid] = levels
	return nil
}

// announceLaunch puts the accepted instance in its account's file before its
// process exists. The same write tells a session manager, which reads the file
// once before it starts its units, whether the account has a background level.
func (h *UserHost) announceLaunch(inst *userInstance) error {
	if h.cfg.OpenLevelFiles == nil {
		return nil
	}
	h.files.mu.Lock()
	defer h.files.mu.Unlock()
	if err := h.openLevelFilesLocked(); err != nil {
		return fmt.Errorf("%w: %w", errStateNotWritten, err)
	}
	h.mu.Lock()
	levels := h.accountLevelsLocked(inst.key.sid)
	h.mu.Unlock()
	if err := h.files.write(inst.key.sid, levels); err != nil {
		return fmt.Errorf("%w: %w", errStateNotWritten, err)
	}
	return nil
}

// awaitAnswer marks an instance ready once its manager answers on the pipe of
// its level. Until then the level is starting.
func (h *UserHost) awaitAnswer(inst *userInstance, proc runtime.UserManagerProc) {
	for wait := 50 * time.Millisecond; ; wait = min(2*wait, 2*time.Second) {
		ctx, cancel := context.WithTimeout(h.life, 5*time.Second)
		err := h.cfg.Answers(ctx, inst.key.sid, inst.key.level, inst.id)
		cancel()
		h.mu.Lock()
		current := !h.closed && h.managers[inst.key] == inst && inst.proc == proc && !inst.uncertain
		if current && err == nil {
			inst.ready = true
			h.levelsChangedLocked()
		}
		h.mu.Unlock()
		if !current || err == nil || !proc.Alive() {
			return
		}
		select {
		case <-time.After(wait):
		case <-h.life.Done():
			return
		}
	}
}
