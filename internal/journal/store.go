package journal

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultMaxSize is the current-file cap before rotate (DESIGN.md §22).
const DefaultMaxSize = 10 << 20 // 10 MiB

// DefaultKeep is the number of rotated archives retained per unit
// (foo.log.1 … foo.log.3).
const DefaultKeep = 3

// DefaultFlushEvery is the timer-flush interval. Sync is not used here.
const DefaultFlushEvery = 100 * time.Millisecond

// followWait is how long Logs Follow=true waits for a new line.
const followWait = time.Second

const followPoll = 50 * time.Millisecond

// Store is a directory of per-unit append-only journal files.
type Store struct {
	dir               string
	maxSize           int64
	keep              int
	flushEvery        time.Duration
	maxDiskSize       int64
	maxDiskFiles      int
	diskMu            sync.Mutex
	disk              diskRetention
	diskGate          chan struct{}
	pruning           map[string]bool // mu; excludes new opens while historical files are removed
	onRetentionRemove func(string) error

	mu            sync.Mutex
	closed        bool
	files         map[string]*unitFile
	protected     map[string]bool // mu; units whose archives have the journal descriptor
	mainCaptures  map[string]*Capture
	origin        atomic.Pointer[Origin]
	diagnostics   captureGroup
	daemonLog     atomic.Pointer[DaemonLog]
	queueMu       sync.Mutex
	captureWake   chan struct{}
	captureQueues map[*captureGroup]*capturePending
	captureOrder  list.List
	queuedRecords int
	writerDone    chan struct{}
	writerErr     error
	queueClosed   bool
	queuedBytes   int64
	dropped       map[string]CaptureStats
	statsOrder    list.List
	retainedNames map[string]bool
	totalStats    CaptureStats
	writeSequence atomic.Uint64
	syncPending   map[string]*journalSync
	syncSlots     chan struct{}
	querySlots    chan struct{}

	// onOpen / onSync / onScan / onEntryID are test hooks (nil in production).
	// onOpen fires after a successful OpenFile; onSync fires immediately
	// before Sync; onScan fires once per decoded line during the unlocked
	// scan (write lock must not be held); onEntryID fires when a line's
	// cursor id is computed.
	// onClose injects retirement failure before native Close; onSynced pauses
	// completed sync publication; onSyncJoin observes a generation-stale join.
	onOpen     func()
	onSync     func()
	onScan     func()
	onEntryID  func()
	onClose    func() error
	onSynced   func()
	onSyncJoin func()
	// Per-store rotation fault seams; nil selects the native file operation.
	onRotateRemove func(string) error
	onRotateRename func(string, string) error
}

// Entry is one journal fragment. v=2 adds Severity, Session, and UserSID.
// v=3 adds Continuation (follows a fragment on the same invocation/stream)
// and Partial (no terminating newline). Older records default these to false.
// V4 leaves raw capture severity unknown, independently of Stream.
type Entry struct {
	Timestamp    time.Time
	Unit         string
	PID          int
	Stream       string
	Message      string
	InvocationID string
	Severity     string
	Session      string
	UserSID      string
	Continuation bool
	Partial      bool
}

type record struct {
	V            int    `json:"v"`
	Timestamp    string `json:"timestamp"`
	Unit         string `json:"unit"`
	PID          int    `json:"pid,omitempty"`
	Stream       string `json:"stream,omitempty"`
	Message      string `json:"message"`
	InvocationID string `json:"invocationId,omitempty"`
	Severity     string `json:"severity"`
	Session      string `json:"session"`
	UserSID      string `json:"userSid"`
	Continuation bool   `json:"continuation,omitempty"`
	Partial      bool   `json:"partial,omitempty"`
}

type unitFile struct {
	mu         sync.Mutex
	unit       string
	path       string
	store      *Store
	f          *os.File
	w          *recordBuffer
	size       int64
	timer      *time.Timer
	closed     bool
	retired    bool
	writeErr   error
	retryDelay time.Duration
	retryAt    time.Time
	rotating   bool
	rotateStep int // keep removes the oldest; keep-1..0 move archives/current
}

// Open creates dir if needed and returns a store rooted there.
func Open(dir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("journal directory required")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{
		dir:           dir,
		maxSize:       DefaultMaxSize,
		keep:          DefaultKeep,
		flushEvery:    DefaultFlushEvery,
		maxDiskSize:   DefaultMaxDiskSize,
		maxDiskFiles:  DefaultMaxDiskFiles,
		diskGate:      make(chan struct{}, 1),
		pruning:       make(map[string]bool),
		files:         make(map[string]*unitFile),
		protected:     make(map[string]bool),
		mainCaptures:  make(map[string]*Capture),
		captureWake:   make(chan struct{}, 1),
		captureQueues: make(map[*captureGroup]*capturePending),
		writerDone:    make(chan struct{}),
		dropped:       make(map[string]CaptureStats),
		syncPending:   make(map[string]*journalSync),
		syncSlots:     make(chan struct{}, 4),
		querySlots:    make(chan struct{}, queryWorkers),
	}
	go s.writeCaptures()
	return s, nil
}

// Dir is the journal root (<base-dir>\journal).
func (s *Store) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// SetOrigin records user-manager identity for subsequent Attach writes.
// Empty Origin is the system-scope default.
func (s *Store) SetOrigin(o Origin) {
	if s == nil {
		return
	}
	s.origin.Store(&o)
}

func (s *Store) snapshotOrigin() Origin {
	if s == nil {
		return Origin{}
	}
	if origin := s.origin.Load(); origin != nil {
		return *origin
	}
	return Origin{}
}

// Close flushes and Syncs every open unit file, then closes them.
// Further Append/Attach writes are dropped. Safe to call more than once.
func (s *Store) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.CloseContext(ctx)
}

// CloseContext bounds waiting for the journal writer. A timed-out writer
// retains its file ownership and finishes cleanup if storage recovers.
func (s *Store) CloseContext(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.queueMu.Lock()
	if !s.queueClosed {
		s.queueClosed = true
		s.wakeCaptureWriterLocked()
	}
	s.queueMu.Unlock()
	select {
	case <-s.writerDone:
		return s.writerErr
	case <-ctx.Done():
		return fmt.Errorf("journal close: %w", ctx.Err())
	}
}

func (s *Store) closeFiles() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	files := make([]*unitFile, 0, len(s.files))
	for _, f := range s.files {
		files = append(files, f)
	}
	s.mu.Unlock()

	var err error
	for _, f := range files {
		if e := f.close(); e != nil {
			s.storageError(f.unit, e)
			if err == nil {
				err = e
			}
		}
	}
	return err
}

// Attach queues stdout and stderr for the unit's journal file, tagging
// each line with invocationID (DESIGN.md §22, §24) and v=2 fields
// (unknown severity; session and user SID from SetOrigin). Empty
// invocationID is replaced with a new ID so isolated journal use still
// correlates a capture. Nil streams are ignored. A nil Store still
// drains so the child cannot block.
func (s *Store) Attach(unit string, pid int, invocationID string, stdout, stderr io.Reader) *Capture {
	unit = canonicalUnit(unit)
	if s == nil {
		return s.AttachConcurrent(unit, pid, invocationID, stdout, stderr)
	}
	if invocationID == "" {
		invocationID = NewInvocationID()
	}
	origin := s.snapshotOrigin()
	group := &captureGroup{}
	group.wg.Add(2)
	done := make(chan struct{})
	capture := &Capture{store: s, unit: unit, done: done}
	s.mu.Lock()
	previous := s.mainCaptures[unit]
	s.mainCaptures[unit] = capture
	s.mu.Unlock()
	// Reserve this invocation before waiting, so concurrent Attach calls form
	// a chain and Wait always observes the newest accepted main capture.
	go func() {
		group.wg.Wait()
		close(done)
		s.mu.Lock()
		if s.mainCaptures[unit] == capture {
			delete(s.mainCaptures, unit)
		}
		s.mu.Unlock()
	}()
	if previous != nil {
		<-previous.done
	}
	for _, stream := range []struct {
		name   string
		reader io.Reader
	}{{"stdout", stdout}, {"stderr", stderr}} {
		go func() {
			defer group.wg.Done()
			s.capture(unit, pid, invocationID, origin, stream.name, stream.reader, group)
		}()
	}
	return capture
}

// Wait joins the current main capture and flushes its unit journal.
func (s *Store) Wait(unit string) { s.WaitContext(context.Background(), unit) }

// WaitContext preserves capture ownership on timeout. Every retry joins the
// same completion; it cannot report success merely because an earlier wait expired.
func (s *Store) WaitContext(ctx context.Context, unit string) bool {
	return s.MainCapture(unit).WaitContext(ctx)
}

// MainCapture returns the unit's main capture as it is now. If all of them have
// ended, it returns a completed one: waiting for it only flushes the journal.
func (s *Store) MainCapture(unit string) *Capture {
	if s == nil {
		return nil
	}
	unit = canonicalUnit(unit)
	s.mu.Lock()
	defer s.mu.Unlock()
	if capture := s.mainCaptures[unit]; capture != nil {
		return capture
	}
	done := make(chan struct{})
	close(done)
	return &Capture{store: s, unit: unit, done: done}
}

func (s *Store) capture(unit string, pid int, inv string, origin Origin, stream string, r io.Reader, group *captureGroup) {
	if r == nil {
		return
	}
	captureFragments(r, func(msg string, continuation, partial bool) {
		s.enqueue(Entry{
			Timestamp:    time.Now().UTC(),
			Unit:         unit,
			PID:          pid,
			Stream:       stream,
			Message:      msg,
			InvocationID: inv,
			Session:      origin.Session,
			UserSID:      origin.UserSID,
			Continuation: continuation,
			Partial:      partial,
		}, group)
	})
}

func (s *Store) append(e Entry) error {
	if s == nil || e.Unit == "" {
		return nil
	}
	e.Unit = canonicalUnit(e.Unit)
	rec := record{
		V:            FormatVersion,
		Timestamp:    e.Timestamp.UTC().Format(time.RFC3339Nano),
		Unit:         e.Unit,
		PID:          e.PID,
		Stream:       e.Stream,
		Message:      e.Message,
		InvocationID: e.InvocationID,
		Severity:     e.Severity,
		Session:      e.Session,
		UserSID:      e.UserSID,
		Continuation: e.Continuation,
		Partial:      e.Partial,
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	for {
		f, err := s.file(e.Unit)
		if err != nil {
			return err
		}
		err = f.write(raw, len(e.Message))
		if !errors.Is(err, errFileRetired) {
			return err
		}
	}
}

func (s *Store) file(unit string) (*unitFile, error) {
	unit = canonicalUnit(unit)
	if decoded, ok := retainedDiskName(unitFileName(unit)); !ok || decoded != unit {
		return nil, errors.New("journal unit name has no unique reversible filename")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, fmt.Errorf("journal closed")
	}
	if s.pruning[unit] {
		return nil, errRetentionBusy
	}
	if s.files == nil {
		s.files = make(map[string]*unitFile)
	}
	f := s.files[unit]
	if f == nil {
		if len(s.files) >= maxUnitFiles {
			return nil, errFileCapacity
		}
		f = &unitFile{
			unit:  unit,
			path:  s.path(unit),
			store: s,
		}
		s.files[unit] = f
	}
	return f, nil
}

func (u *unitFile) write(raw []byte, messageBytes int) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.retired {
		return errFileRetired
	}
	if u.closed {
		return fmt.Errorf("journal file closed")
	}
	if u.rotating {
		if err := u.rotateLocked(); err != nil {
			return err
		}
	}
	if u.f == nil {
		if err := u.openLocked(); err != nil {
			return err
		}
	}
	if u.writeErr != nil {
		if time.Now().Before(u.retryAt) {
			return u.writeErr
		}
		if err := u.flushLocked(); err != nil {
			return err
		}
	}
	max := u.store.maxSize
	if max <= 0 {
		max = DefaultMaxSize
	}
	if u.size > 0 && u.size+int64(len(raw)) > max {
		if err := u.rotateLocked(); err != nil {
			return err
		}
	}
	if err := u.store.reserveDisk(u.unit, int64(len(raw)), false); err != nil {
		return err
	}
	if err := u.w.append(raw, messageBytes); err != nil {
		u.store.releaseDisk(u.unit, int64(len(raw)))
		u.writeFailureLocked(err)
		return err
	}
	u.size += int64(len(raw))
	u.store.writeSequence.Add(1)
	u.scheduleFlushLocked()
	return nil
}

func (u *unitFile) openLocked() error {
	if err := u.protectArchivesLocked(); err != nil {
		return err
	}
	// Reserve a possible new file and the interrupted-tail repair byte before
	// native creation. The final size replaces this conservative reservation.
	if err := u.store.reserveDisk(u.unit, 1, true); err != nil {
		return err
	}
	f, err := openJournalFile(u.path)
	if err != nil {
		u.store.releaseDisk(u.unit, 1)
		return err
	}
	size, repaired, err := repairJournalTail(f)
	if err != nil {
		_ = f.Close()
		return err
	}
	if repaired {
		u.store.storageError(u.unit, fmt.Errorf("recovered journal record boundary after interrupted write"))
	}
	u.f = f
	u.w = &recordBuffer{writer: f}
	u.size = size
	u.store.observeDisk(u.unit, size)
	if u.store.onOpen != nil {
		u.store.onOpen()
	}
	return nil
}

// protectArchivesLocked applies the journal descriptor to archives that an
// older version may have created with inherited directory ACLs. Later archives
// are renamed from a protected file, so once per unit and store is enough.
func (u *unitFile) protectArchivesLocked() error {
	s := u.store
	s.mu.Lock()
	done := s.protected[u.unit]
	s.mu.Unlock()
	if done {
		return nil
	}
	keep := u.store.keep
	if keep <= 0 {
		keep = DefaultKeep
	}
	for i := 1; i <= keep; i++ {
		if err := protectJournalArchive(fmt.Sprintf("%s.%d", u.path, i)); err != nil {
			return fmt.Errorf("journal archive %d: %w", i, err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.protected) >= maxUnitFiles {
		clear(s.protected)
	}
	s.protected[u.unit] = true
	return nil
}

func (u *unitFile) scheduleFlushLocked() {
	if u.timer != nil || u.closed {
		return
	}
	every := u.store.flushEvery
	if every <= 0 {
		every = DefaultFlushEvery
	}
	if retry := time.Until(u.retryAt); retry > every {
		every = retry
	}
	var scheduled *time.Timer
	scheduled = time.AfterFunc(every, func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.timer != scheduled {
			return
		}
		u.timer = nil
		if u.closed {
			return
		}
		u.store.storageError(u.unit, u.flushLocked())
	})
	u.timer = scheduled
}

func (u *unitFile) flushLocked() error {
	if u.w == nil {
		return nil
	}
	err := u.w.Flush()
	if err != nil {
		u.writeFailureLocked(err)
	} else {
		u.writeErr = nil
		u.retryDelay = 0
		u.retryAt = time.Time{}
	}
	return err
}

func (u *unitFile) writeFailureLocked(err error) {
	u.writeErr = err
	u.retryDelay = min(max(time.Second, u.retryDelay*2), 30*time.Second)
	u.retryAt = time.Now().Add(u.retryDelay)
	if u.timer != nil {
		u.timer.Stop()
		u.timer = nil
	}
	u.scheduleFlushLocked()
}

func (u *unitFile) syncLocked() error {
	if u.rotating {
		return u.rotateLocked()
	}
	if err := u.flushLocked(); err != nil {
		return err
	}
	if u.f == nil {
		return nil
	}
	if u.store.onSync != nil {
		u.store.onSync()
	}
	return u.f.Sync()
}

func (u *unitFile) rotateLocked() error {
	keep := u.store.keep
	if keep <= 0 {
		keep = DefaultKeep
	}
	if !u.rotating {
		if err := u.syncLocked(); err != nil {
			return err
		}
		if u.f != nil {
			if u.store.onClose != nil {
				if err := u.store.onClose(); err != nil {
					return err
				}
			}
			if err := u.f.Close(); err != nil {
				return err
			}
			u.f, u.w = nil, nil
		}
		u.rotating, u.rotateStep = true, keep
	}
	remove, rename := os.Remove, os.Rename
	if u.store.onRotateRemove != nil {
		remove = u.store.onRotateRemove
	}
	if u.store.onRotateRename != nil {
		rename = u.store.onRotateRename
	}
	base := u.path
	// Resume the failed step. Repeating completed shifts could evict retained
	// generations on every retry, even though no new record was accepted.
	for u.rotateStep >= 0 {
		i := u.rotateStep
		var err error
		switch i {
		case keep:
			err = remove(fmt.Sprintf("%s.%d", base, keep))
		case 0:
			err = rename(base, base+".1")
		default:
			err = rename(fmt.Sprintf("%s.%d", base, i), fmt.Sprintf("%s.%d", base, i+1))
		}
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("journal rotation step %d: %w", i, err)
		}
		u.store.rotatedDisk(u.unit, i, keep, err == nil)
		u.rotateStep--
	}
	if err := u.openLocked(); err != nil {
		return err
	}
	u.rotating = false
	return nil
}

func (u *unitFile) close() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.closed = true
	if u.timer != nil {
		u.timer.Stop()
		u.timer = nil
	}
	err := u.syncLocked()
	if err != nil && u.w != nil {
		records, messageBytes := u.w.pendingLoss()
		u.store.queueMu.Lock()
		u.store.addStatsLocked(u.unit, CaptureStats{DroppedRecords: records, DroppedBytes: messageBytes})
		u.store.queueMu.Unlock()
	}
	if u.f != nil {
		if e := u.f.Close(); e != nil && err == nil {
			err = e
		}
		u.f = nil
		u.w = nil
	}
	return err
}

func (s *Store) syncUnit(unit string) error {
	f := s.fileExisting(unit)
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	return f.syncLocked()
}

func (s *Store) fileExisting(unit string) *unitFile {
	unit = canonicalUnit(unit)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.files == nil {
		return nil
	}
	return s.files[unit]
}

// Read returns stored entries for unit, in write order. A missing file
// is an empty snapshot, not an error.
func (s *Store) Read(unit string) ([]Entry, error) {
	got, _, err := s.Query(unit, time.Time{}, "")
	return got, err
}

// Query returns entries for unit at or after since (zero = no lower bound),
// or those after cursor (opaque, from a previous Query). With a cursor since
// does not apply: a relative one has moved past the cursor after a silence.
// The returned cursor is positioned after the last entry in the result, or
// equals the input cursor when the result is empty. Records whose unit field
// does not match are dropped (no cross-unit bleed).
//
// The current file is flushed and all generations are opened under the
// per-unit write lock, then that lock is released before the scan. Rotation
// renames the open files, whose content only grows, so reading them unlocked
// is safe; capture/append wait only for the flush and the opens.
func (s *Store) Query(unit string, since time.Time, cursor string) ([]Entry, string, error) {
	entries, next, _, err := s.QueryPage(unit, since, cursor, 0)
	return entries, next, err
}

// QueryPage bounds the sum of JSON-encoded Entry sizes (including separators).
// A zero budget is unlimited. The cursor always follows the last returned
// entry; more indicates that another entry was found beyond the page budget.
// Each call has a five-second deadline and shares bounded query admission.
func (s *Store) QueryPage(unit string, since time.Time, cursor string, maxBytes int) ([]Entry, string, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultQueryTimeout)
	defer cancel()
	return s.QueryPageContext(ctx, unit, since, cursor, maxBytes)
}

func (s *Store) queryPage(ctx context.Context, unit string, since time.Time, cursor string, maxBytes int) ([]Entry, string, bool, error) {
	if s == nil {
		return nil, cursor, false, nil
	}
	unit = canonicalUnit(unit)
	logs, err := s.openLogs(ctx, unit)
	defer closeLogs(logs)
	if err != nil {
		return []Entry{}, cursor, false, err
	}
	return s.scan(ctx, unit, logs, since, cursor, maxBytes)
}

func closeLogs(logs []*os.File) {
	for _, log := range logs {
		_ = log.Close()
	}
}

// openLogs opens all generations of a unit's journal, oldest first. The unit's
// file record is held meanwhile, also when there is no writer yet, so that a
// rotation between two opens cannot hide a generation. The caller closes what
// is returned, also with an error.
func (s *Store) openLogs(ctx context.Context, unit string) ([]*os.File, error) {
	for {
		u, err := s.file(unit)
		if err != nil {
			// The store admits no new record now. What is on disk can be read.
			if u = s.fileExisting(unit); u == nil {
				return s.openGenerations(unit)
			}
		}
		u.mu.Lock()
		if u.retired {
			u.mu.Unlock()
			continue
		}
		if err := ctx.Err(); err != nil {
			u.releaseReadLocked()
			u.mu.Unlock()
			return nil, err
		}
		// After a failed write the retry has its own time. Until then the
		// reader gets what is on disk.
		if !u.closed && (u.writeErr == nil || !time.Now().Before(u.retryAt)) {
			s.storageError(unit, u.flushLocked())
		}
		logs, err := s.openGenerations(unit)
		u.releaseReadLocked()
		u.mu.Unlock()
		return logs, err
	}
}

// releaseReadLocked gives up a record that no writer uses.
func (u *unitFile) releaseReadLocked() {
	if u.f == nil && !u.rotating && !u.closed {
		u.retireLocked()
	}
}

func (s *Store) openGenerations(unit string) ([]*os.File, error) {
	var logs []*os.File
	for _, path := range s.logPaths(unit) {
		f, err := openJournalRead(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return logs, err
		}
		logs = append(logs, f)
	}
	return logs, nil
}

// scan reads the page after cursor, or from since on without one.
//
// The lines of a journal are only nearly in order of time: stdout, stderr and
// daemon lines overtake each other. The cursor names its line by an ID, which
// starts with the time, and by how many equal lines precede it. So the lines
// before the start need to be counted as well, which is slow in a long journal.
// The first look therefore counts only those of the cursor's own time. It
// notices when that could give a wrong count, and then more are counted.
func (s *Store) scan(ctx context.Context, unit string, logs []*os.File, since time.Time, cursor string, maxBytes int) ([]Entry, string, bool, error) {
	if cursor == "" {
		page, err := s.scanFrom(ctx, unit, logs, logStart{found: true, since: since}, maxBytes)
		return page.entries, page.next, page.more, err
	}
	id, n := parseCursor(cursor)
	from := logStart{id: id, n: n, at: cursorTime(id)}
	near := from.at.Add(-logDisorder)
	var page logPage
	var err error
	for _, from.lost = range []bool{false, true} {
		for _, from.count = range []time.Time{endOfTime, near, {}} {
			page, err = s.scanFrom(ctx, unit, logs, from, maxBytes)
			if err != nil || !page.recount {
				break
			}
		}
		if err != nil || page.found {
			break
		}
	}
	if page.next == "" {
		page.next = cursor
	}
	return page.entries, page.next, page.more, err
}

// logDisorder is more than lines of one unit are normally written out of order.
// The line of an exit has the time of the exit, and a long ExecStop= can come
// before it is written; that matters only once the line of a cursor is gone.
const logDisorder = time.Minute

// endOfTime is later than any time a record can hold.
var endOfTime = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)

// logStart is where a page begins.
type logStart struct {
	found bool      // at the first line, from since on
	since time.Time // zero for no lower bound
	id    string    // else after the nth line with this ID
	n     int
	at    time.Time // the time in that ID
	lost  bool      // that line is gone: at the first line that may have followed it
	count time.Time // before the start, count lines from this time on, and those of at
}

func (from *logStart) resumesAt(t time.Time) bool {
	return from.lost && !t.Before(from.at.Add(-logDisorder))
}

func (from *logStart) counts(t time.Time) bool {
	return !t.Before(from.count) || t.Equal(from.at)
}

type logPage struct {
	entries []Entry
	next    string // cursor of the last entry; empty without entries
	more    bool
	found   bool // the start was found
	recount bool // nothing was read: from.count has to be earlier
}

func (s *Store) scanFrom(ctx context.Context, unit string, logs []*os.File, from logStart, maxBytes int) (logPage, error) {
	page := logPage{entries: []Entry{}, found: from.found}
	used := 0
	seen := map[string]int{}
	var skipped time.Time // the newest line that was not counted
	skip := func(t time.Time) {
		if t.After(skipped) {
			skipped = t
		}
	}
	for _, log := range logs {
		if _, err := log.Seek(0, io.SeekStart); err != nil {
			return page, err
		}
		sc := bufio.NewScanner(log)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			if err := ctx.Err(); err != nil {
				return page, err
			}
			line := sc.Bytes()
			if len(line) == 0 {
				continue
			}
			if !page.found {
				if t, ok := recordTime(line); ok && !from.resumesAt(t) && !from.counts(t) {
					skip(t)
					continue
				}
			}
			e, ok := decodeRecord(line)
			if !ok {
				continue
			}
			if s.onScan != nil {
				s.onScan()
			}
			if canonicalUnit(e.Unit) != unit {
				continue
			}
			if !from.since.IsZero() && e.Timestamp.Before(from.since) {
				continue
			}
			page.found = page.found || from.resumesAt(e.Timestamp)
			if !from.counts(e.Timestamp) {
				if !page.found {
					skip(e.Timestamp)
					continue
				}
				if !e.Timestamp.After(skipped) {
					return logPage{recount: true}, nil // an equal line may have been skipped
				}
			}
			id := s.idFor(e)
			seen[id]++
			if !page.found {
				page.found = id == from.id && seen[id] == from.n
				continue
			}
			if maxBytes > 0 {
				raw, err := json.Marshal(e)
				if err != nil {
					return page, err
				}
				if used+len(raw)+1 > maxBytes {
					if len(page.entries) == 0 {
						return page, fmt.Errorf("journal entry exceeds log response budget")
					}
					page.more = true
					return page, nil
				}
				used += len(raw) + 1
			}
			page.entries = append(page.entries, e)
			page.next = formatCursor(id, seen[id])
		}
		if err := sc.Err(); err != nil {
			return page, err
		}
	}
	return page, nil
}

func (s *Store) idFor(e Entry) string {
	if s != nil && s.onEntryID != nil {
		s.onEntryID()
	}
	return entryID(e)
}

func (s *Store) logPaths(unit string) []string {
	base := s.path(unit)
	keep := s.keep
	if keep <= 0 {
		keep = DefaultKeep
	}
	paths := make([]string, 0, keep+1)
	for i := keep; i >= 1; i-- {
		paths = append(paths, fmt.Sprintf("%s.%d", base, i))
	}
	paths = append(paths, base)
	return paths
}

func decodeRecord(line []byte) (Entry, bool) {
	var rec record
	if err := json.Unmarshal(line, &rec); err != nil {
		return Entry{}, false
	}
	e := Entry{
		Unit:         rec.Unit,
		PID:          rec.PID,
		Stream:       rec.Stream,
		Message:      rec.Message,
		InvocationID: rec.InvocationID,
		Severity:     rec.Severity,
		Session:      rec.Session,
		UserSID:      rec.UserSID,
		Continuation: rec.Continuation,
		Partial:      rec.Partial,
	}
	if rec.Timestamp != "" {
		if t, err := time.Parse(time.RFC3339Nano, rec.Timestamp); err == nil {
			e.Timestamp = t
		} else if t, err := time.Parse(time.RFC3339, rec.Timestamp); err == nil {
			e.Timestamp = t
		}
	}
	return e, true
}

// recordTime reads the time from the start of a record, which is the same in
// every version, without decoding the rest. It reports false for other lines.
func recordTime(line []byte) (t time.Time, ok bool) {
	rest, ok := bytes.CutPrefix(line, []byte(`{"v":`))
	if !ok {
		return t, false
	}
	rest, ok = bytes.CutPrefix(bytes.TrimLeft(rest, "0123456789"), []byte(`,"timestamp":"`))
	if !ok {
		return t, false
	}
	stamp, _, ok := bytes.Cut(rest, []byte(`"`))
	return t, ok && t.UnmarshalText(stamp) == nil
}

func entryID(e Entry) string {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%d\x00%s\x00%s\x00%s", e.PID, e.Stream, e.Message, e.InvocationID)
	ts := ""
	if !e.Timestamp.IsZero() {
		ts = e.Timestamp.UTC().Format(time.RFC3339Nano)
	}
	return ts + " " + strconv.FormatUint(h.Sum64(), 16)
}

func formatCursor(id string, n int) string {
	if n < 1 {
		n = 1
	}
	return id + " " + strconv.Itoa(n)
}

func parseCursor(cursor string) (id string, n int) {
	n = 1
	if cursor == "" {
		return "", 1
	}
	i := strings.LastIndexByte(cursor, ' ')
	if i < 0 {
		return cursor, 1
	}
	if v, err := strconv.Atoi(cursor[i+1:]); err == nil && v > 0 {
		return cursor[:i], v
	}
	return cursor, 1
}

func cursorTime(id string) time.Time {
	if id == "" {
		return time.Time{}
	}
	ts, _, _ := strings.Cut(id, " ")
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		return t
	}
	return time.Time{}
}

func (s *Store) path(unit string) string {
	return filepath.Join(s.dir, unitFileName(canonicalUnit(unit)))
}

func canonicalUnit(unit string) string {
	return strings.ToLower(strings.TrimSpace(unit))
}

// FollowWait is the server-side poll budget when LogsParams.Follow is set.
func FollowWait() time.Duration { return followWait }

// FollowPoll is the sleep between Follow re-reads.
func FollowPoll() time.Duration { return followPoll }
