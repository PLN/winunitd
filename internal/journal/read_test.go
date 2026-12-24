package journal

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

const readUnit = "alpha.service"

var readTime = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

func appendAt(t *testing.T, s *Store, stamp time.Time, stream, msg string) {
	t.Helper()
	if err := s.append(Entry{Unit: readUnit, Timestamp: stamp, Stream: stream, Message: msg}); err != nil {
		t.Fatal(err)
	}
}

func messages(entries []Entry) []string {
	var out []string
	for _, e := range entries {
		out = append(out, e.Message)
	}
	return out
}

// logs --follow --since 1h sends both on every poll, and after an hour of
// silence the lower bound has passed the cursor's own line.
func TestCursorOutlivesRelativeSince(t *testing.T) {
	s := testStore(t)
	appendAt(t, s, readTime, "stdout", "before")
	_, cursor, err := s.Query(readUnit, readTime.Add(-time.Hour), "")
	if err != nil || cursor == "" {
		t.Fatal(cursor, err)
	}
	later := readTime.Add(61 * time.Minute)
	appendAt(t, s, later, "stdout", "after")
	got, _, err := s.Query(readUnit, later.Add(-time.Hour), cursor)
	if err != nil || !slices.Equal(messages(got), []string{"after"}) {
		t.Fatalf("after the silence: %q, %v", messages(got), err)
	}
}

// A reader has all four generations open while the writer rotates twice. The
// writer loses nothing and the reader sees the journal as it was.
func TestReadDuringRotation(t *testing.T) {
	s := testStore(t)
	s.maxSize = 1
	for i, msg := range []string{"1", "2", "3", "4"} {
		appendAt(t, s, readTime.Add(time.Duration(i)*time.Second), "stdout", msg)
	}
	// Without a writer the reader reserves the record itself, and gives it up.
	if err := s.syncAndRetireUnit(readUnit); err != nil {
		t.Fatal(err)
	}
	rotated := false
	s.onScan = func() {
		if rotated {
			return
		}
		rotated = true
		if s.fileExisting(readUnit) != nil {
			t.Error("the reader kept the unit's file record")
		}
		group := &captureGroup{}
		for i, msg := range []string{"5", "6"} {
			s.enqueue(Entry{Unit: readUnit, Timestamp: readTime.Add(time.Duration(4+i) * time.Second), Message: msg}, group)
		}
		group.wg.Wait()
	}
	got, err := s.Read(readUnit)
	if err != nil || !slices.Equal(messages(got), []string{"1", "2", "3", "4"}) {
		t.Errorf("read during rotation: %q, %v", messages(got), err)
	}
	if stats := s.CaptureStats(readUnit); stats != (CaptureStats{}) {
		t.Errorf("rotation during a read: %+v", stats)
	}
	got, err = s.Read(readUnit)
	if err != nil || !slices.Equal(messages(got), []string{"3", "4", "5", "6"}) {
		t.Errorf("read after rotation: %q, %v", messages(got), err)
	}
}

// Streams are written a few microseconds out of order. When the first page ends
// at such a line in an archive, the next page must go on after it.
func TestCursorInArchiveWrittenOutOfOrder(t *testing.T) {
	s := testStore(t)
	const budget = 1<<20 - 4096
	body := strings.Repeat("x", 63*1024)
	for i := range 16 {
		stamp, stream := readTime.Add(time.Duration(i+2)*time.Microsecond), "stdout"
		if i == 15 {
			stamp, stream = readTime.Add(time.Microsecond), "daemon"
		}
		appendAt(t, s, stamp, stream, body)
	}
	s.maxSize = 1
	appendAt(t, s, readTime.Add(time.Second), "stdout", "last"+body)
	first, cursor, more, err := s.QueryPage(readUnit, time.Time{}, "", budget)
	if err != nil || len(first) != 16 || !more {
		t.Fatalf("first page: %d entries, more=%v, %v", len(first), more, err)
	}
	second, next, more, err := s.QueryPage(readUnit, time.Time{}, cursor, budget)
	if err != nil || len(second) != 1 || !strings.HasPrefix(second[0].Message, "last") || more || next == cursor {
		t.Fatalf("second page: %d entries, more=%v, moved=%v, %v", len(second), more, next != cursor, err)
	}
}

// An archive can end before the cursor's time and still hold the cursor's line.
func TestCursorInSkippedArchive(t *testing.T) {
	s := testStore(t)
	appendAt(t, s, readTime.Add(2*time.Microsecond), "stdout", "cursor")
	appendAt(t, s, readTime.Add(time.Microsecond), "stderr", "late")
	s.maxSize = 1
	appendAt(t, s, readTime.Add(time.Second), "stdout", "new")
	all, err := s.Read(readUnit)
	if err != nil || len(all) != 3 {
		t.Fatal(messages(all), err)
	}
	got, _, err := s.Query(readUnit, time.Time{}, formatCursor(entryID(all[0]), 1))
	if err != nil || !slices.Equal(messages(got), []string{"late", "new"}) {
		t.Fatalf("after the cursor: %q, %v", messages(got), err)
	}
}

// Another line can get between two equal ones of the same instant. The cursor
// counts equal lines, so a follower must not get the last two on every poll.
func TestCursorAfterEqualLinesOutOfOrder(t *testing.T) {
	s := testStore(t)
	appendAt(t, s, readTime, "stdout", "same")
	appendAt(t, s, readTime.Add(time.Microsecond), "daemon", "between")
	_, cursor, err := s.Query(readUnit, time.Time{}, "")
	if err != nil {
		t.Fatal(err)
	}
	appendAt(t, s, readTime, "stdout", "same")
	got, cursor, err := s.Query(readUnit, time.Time{}, cursor)
	if err != nil || !slices.Equal(messages(got), []string{"same"}) {
		t.Fatalf("after the line between: %q, %v", messages(got), err)
	}
	if got, _, err = s.Query(readUnit, time.Time{}, cursor); err != nil || len(got) != 0 {
		t.Fatalf("the next poll repeats %q, %v", messages(got), err)
	}
}

// Retention can remove a whole journal between two polls of a follower.
func TestCursorWhoseLineIsGone(t *testing.T) {
	s := testStore(t)
	appendAt(t, s, readTime.Add(time.Second), "stdout", "one")
	appendAt(t, s, readTime.Add(2*time.Second), "stdout", "two")
	gone := formatCursor(entryID(Entry{Timestamp: readTime, Stream: "stdout", Message: "gone"}), 1)
	got, next, err := s.Query(readUnit, time.Time{}, gone)
	if err != nil || !slices.Equal(messages(got), []string{"one", "two"}) || next == gone {
		t.Fatalf("after a lost cursor: %q, %v", messages(got), err)
	}
}

type fullDisk struct{ attempts int }

func (d *fullDisk) Write([]byte) (int, error) {
	d.attempts++
	return 0, errors.New("disk full")
}

func TestQueryReportsFailedFlushAndKeepsItsRetryTime(t *testing.T) {
	s := testStore(t)
	appendAt(t, s, readTime, "stdout", "saved")
	if err := s.syncUnit(readUnit); err != nil {
		t.Fatal(err)
	}
	file := s.fileExisting(readUnit)
	disk := &fullDisk{}
	file.mu.Lock()
	file.w.writer = disk
	file.mu.Unlock()
	s.flushEvery = time.Hour
	appendAt(t, s, readTime.Add(time.Second), "stdout", "buffered")
	for range 4 {
		got, err := s.Read(readUnit)
		if err != nil || !slices.Equal(messages(got), []string{"saved"}) {
			t.Fatalf("query during the failure: %q, %v", messages(got), err)
		}
	}
	file.mu.Lock()
	attempts := disk.attempts
	file.w.writer = file.f
	file.mu.Unlock()
	if attempts != 1 {
		t.Errorf("four queries tried to write %d times within the retry time", attempts)
	}
	if stats := s.CaptureStats(readUnit); stats.StorageErrors != 1 || stats.LastStorageError != "disk full" {
		t.Errorf("failure not reported: %+v", stats)
	}
}
