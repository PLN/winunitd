package journal

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"strconv"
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

// writeJournal writes one generation. A message ends in its time in
// microseconds from readTime, so equal messages are equal lines.
func writeJournal(t *testing.T, s *Store, suffix string, lines ...string) {
	t.Helper()
	var b bytes.Buffer
	for _, line := range lines {
		_, at, _ := strings.Cut(line, "@")
		us, err := strconv.Atoi(at)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(journalJSONLine(readTime.Add(time.Duration(us)*time.Microsecond), readUnit, line))
	}
	if err := os.WriteFile(s.path(readUnit)+suffix, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Lines of several streams are written out of order, also across a rotation,
// some are equal, and the clock can be set back. Every line is the last one of a
// page here, and each page has to go on where the previous one ended.
func TestPagingReturnsEveryLineOnce(t *testing.T) {
	s := testStore(t)
	const hourAgo = "clock@-3600000000"
	writeJournal(t, s, ".2", hourAgo)
	writeJournal(t, s, ".1", "A@2", "E@1")
	writeJournal(t, s, "", "B@2", "A@2", "C@3", "D@1", hourAgo, "F@4")
	want := []string{hourAgo, "A@2", "E@1", "B@2", "A@2", "C@3", "D@1", hourAgo, "F@4"}
	var got []string
	cursor := ""
	for more := true; more && len(got) <= len(want); {
		var page []Entry
		var err error
		page, cursor, more, err = s.QueryPage(readUnit, time.Time{}, cursor, 250)
		if err != nil || len(page) != 1 {
			t.Fatalf("after %q: %q, %v", got, messages(page), err)
		}
		got = append(got, messages(page)...)
	}
	if !slices.Equal(got, want) {
		t.Errorf("paged %q\nwant  %q", got, want)
	}
}

// The next poll of a follower comes after a rotation, and the new lines hold an
// older one and one equal to the line of the cursor.
func TestFollowAcrossRotationWithEqualLines(t *testing.T) {
	s := testStore(t)
	appendAt(t, s, readTime, "stdout", "ready")
	_, cursor, err := s.Query(readUnit, time.Time{}, "")
	if err != nil {
		t.Fatal(err)
	}
	appendAt(t, s, readTime.Add(-time.Microsecond), "stderr", "late")
	s.maxSize = 1
	appendAt(t, s, readTime, "stdout", "ready")
	appendAt(t, s, readTime.Add(time.Microsecond), "stdout", "last")
	got, cursor, err := s.Query(readUnit, time.Time{}, cursor)
	if err != nil || !slices.Equal(messages(got), []string{"late", "ready", "last"}) {
		t.Fatalf("after the first ready: %q, %v", messages(got), err)
	}
	if got, _, err = s.Query(readUnit, time.Time{}, cursor); err != nil || len(got) != 0 {
		t.Fatalf("the next poll repeats %q, %v", messages(got), err)
	}
}

// The last line of a later archive can be older than the cursor.
func TestCursorBeforeArchiveThatEndsWithAnOlderLine(t *testing.T) {
	s := testStore(t)
	writeJournal(t, s, ".2", "old@1", "cursor@2")
	writeJournal(t, s, ".1", "new@1000", "late@1")
	writeJournal(t, s, "", "last@2000")
	all, err := s.Read(readUnit)
	if err != nil || len(all) != 5 {
		t.Fatal(messages(all), err)
	}
	got, _, err := s.Query(readUnit, time.Time{}, formatCursor(entryID(all[1]), 1))
	if err != nil || !slices.Equal(messages(got), []string{"new@1000", "late@1", "last@2000"}) {
		t.Fatalf("after the cursor: %q, %v", messages(got), err)
	}
}

// Rotation can remove the cursor's line between two polls. All that is left was
// written after it, also a line with a slightly older time.
func TestCursorWhoseLineWasRotatedAway(t *testing.T) {
	s := testStore(t)
	s.maxSize = 1
	appendAt(t, s, readTime, "stdout", "gone")
	_, cursor, err := s.Query(readUnit, time.Time{}, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"late", "two", "three", "four"}
	for i, msg := range want {
		appendAt(t, s, readTime.Add(time.Duration(i*2-1)*time.Microsecond), "stdout", msg)
	}
	got, next, err := s.Query(readUnit, time.Time{}, cursor)
	if err != nil || !slices.Equal(messages(got), want) || next == cursor {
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
