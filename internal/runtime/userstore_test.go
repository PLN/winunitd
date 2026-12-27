package runtime

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PLN/winunitd/internal/protocol"
)

func writeTestFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readTree(t *testing.T, root string) map[string]string {
	t.Helper()
	files := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		rel, _ := filepath.Rel(root, path)
		files[filepath.ToSlash(rel)] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// copyRun stands in for the one-time process: it copies in the test's own.
type copyRun struct {
	err     error
	killErr error
}

func (p *copyRun) PID() int                   { return 1 }
func (p *copyRun) SID() string                { return aliceSID }
func (p *copyRun) Alive() bool                { return false }
func (p *copyRun) Wait(context.Context) error { return p.err }
func (p *copyRun) Kill() error                { return p.killErr }

// storesFixture has the units of alice in profile. Its directories are plain
// ones, because their protection needs an elevated process.
type storesFixture struct {
	*UserStores
	t             *testing.T
	root, profile string
	scanErr       error // of the linger records
	runs          int
	copy          func(dir string) *copyRun // replaces the copy when set
}

func newStoresFixture(t *testing.T, lingering ...string) *storesFixture {
	t.Helper()
	f := &storesFixture{t: t, root: t.TempDir(), profile: t.TempDir()}
	for _, sid := range lingering {
		f.setLinger(sid, `{"sid":"`+sid+`"}`)
	}
	f.restart()
	return f
}

func (f *storesFixture) setLinger(sid, record string) {
	f.t.Helper()
	writeTestFile(f.t, filepath.Join(f.root, "linger", sid), record)
}

// restart is a new service on the same data root.
func (f *storesFixture) restart() {
	f.UserStores = NewUserStores(UserStoresConfig{
		DataRoot: f.root, Exe: "winunitd.exe",
		Start: func(spec UserManagerSpec) (UserManagerProc, error) {
			f.runs++
			sid, dir, ok := StoreCopyArgs(UserManagerArgs(spec.SID, spec.ExtraArgs))
			if !ok || sid != aliceSID || !spec.LoadProfile {
				f.t.Errorf("copy run %+v", spec)
			}
			if f.copy != nil {
				return f.copy(dir), nil
			}
			return &copyRun{err: copyUnits(filepath.Join(f.profile, "winunitd"), dir)}, nil
		},
	})
	f.fullRights = func(*UserToken) (bool, error) { return true, nil }
	f.readDir = func(dir string) ([]os.DirEntry, error) {
		if f.scanErr != nil {
			return nil, f.scanErr
		}
		return os.ReadDir(dir)
	}
	f.prepareDir = func(_ context.Context, root, sid, name string, _ bool) error {
		return os.MkdirAll(filepath.Join(root, UserStoresDir, sid, name), 0o755)
	}
}

func (f *storesFixture) start(sid string, level protocol.Level) (string, error) {
	return f.Prepare(context.Background(), sid, level, &UserToken{Info: UserInfo{SID: sid, LocalAppData: f.profile}})
}

func (f *storesFixture) mustStart(sid string, level protocol.Level) string {
	f.t.Helper()
	dir, err := f.start(sid, level)
	if err != nil {
		f.t.Fatal(err)
	}
	return dir
}

func (f *storesFixture) store(sid string) string {
	return filepath.Join(f.root, UserStoresDir, sid, "background")
}

var aliceUnits = map[string]string{
	"units/job.service":                  "[Service]\r\nExecStart=job.exe\r\n",
	"units/job.timer":                    "\xef\xbb\xbf[Timer]\nOnBootSec=1\n",
	"enabled/timers.target/job.timer":    "job.timer\n",
	"enabled/default.target/job.service": "job.service\n",
	"enabled/boot.target/Job":            "job.service\n",
	"runtime/timers/job.timer.json":      `{"version":2,"lastActual":"2026-01-02T03:04:05Z"}`,
}

func (f *storesFixture) writeProfile() {
	f.t.Helper()
	for name, text := range aliceUnits {
		writeTestFile(f.t, filepath.Join(f.profile, "winunitd", filepath.FromSlash(name)), text)
	}
	for _, other := range []string{"journal/1.log", "units/notes.txt", "units/old/job.service", "runtime/timers/.timer-123", "daemon/daemon.log"} {
		writeTestFile(f.t, filepath.Join(f.profile, "winunitd", filepath.FromSlash(other)), "not copied")
	}
}

func TestUpgradeCopiesUnitsOnce(t *testing.T) {
	f := newStoresFixture(t, aliceSID)
	f.writeProfile()
	before := readTree(t, f.profile)

	if dir := f.mustStart(aliceSID, protocol.LevelBackground); dir != f.store(aliceSID) {
		t.Fatalf("base directory %s", dir)
	}
	if got := readTree(t, f.store(aliceSID)); !maps.Equal(got, aliceUnits) {
		t.Fatalf("copied %v", got)
	}
	if after := readTree(t, f.profile); !maps.Equal(after, before) {
		t.Fatal("the copy changed the profile")
	}

	// From here on the store is the account's. Even its loss copies nothing.
	writeTestFile(t, filepath.Join(f.store(aliceSID), "units", "job.service"), "changed")
	f.restart()
	f.mustStart(aliceSID, protocol.LevelBackground)
	if data, _ := os.ReadFile(filepath.Join(f.store(aliceSID), "units", "job.service")); string(data) != "changed" {
		t.Fatalf("the store was overwritten: %q", data)
	}
	if err := os.RemoveAll(f.store(aliceSID)); err != nil {
		t.Fatal(err)
	}
	f.mustStart(aliceSID, protocol.LevelBackground)
	if got := readTree(t, f.store(aliceSID)); len(got) != 0 || f.runs != 1 {
		t.Fatalf("copied again: %v after %d runs", got, f.runs)
	}
}

func TestInterruptedCopyIsMadeAgain(t *testing.T) {
	f := newStoresFixture(t, aliceSID)
	f.writeProfile()
	f.copy = func(dir string) *copyRun {
		writeTestFile(t, filepath.Join(dir, "units", "half.service"), "half")
		writeTestFile(t, filepath.Join(dir, copyErrorName), "the disk is full")
		return &copyRun{err: &ExitStatus{Code: 1}}
	}
	_, err := f.start(aliceSID, protocol.LevelBackground)
	var refused *StoreRefusedError
	if !errors.As(err, &refused) || refused.Level != protocol.LevelBackground || !strings.Contains(err.Error(), "the disk is full") {
		t.Fatalf("failed copy: %v", err)
	}
	if _, err := os.Stat(f.store(aliceSID)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a failed copy left a store: %v", err)
	}

	// While the failed run may still write, nothing else is started.
	stuck := &copyRun{killErr: errors.New("still running")}
	f.copy = func(string) *copyRun { return stuck }
	for range 2 {
		if _, err := f.start(aliceSID, protocol.LevelBackground); err == nil || !strings.Contains(err.Error(), "still running") {
			t.Fatalf("unconfirmed end: %v", err)
		}
	}
	if f.runs != 2 {
		t.Fatalf("%d runs beside one that has not ended", f.runs)
	}
	stuck.killErr, f.copy = nil, nil

	// The service died in the middle: only the staging directory is left.
	f.restart()
	writeTestFile(t, filepath.Join(f.root, UserStoresDir, aliceSID, copyStagingName, "units", "half.service"), "half")
	f.mustStart(aliceSID, protocol.LevelBackground)
	if got := readTree(t, f.store(aliceSID)); !maps.Equal(got, aliceUnits) {
		t.Fatalf("after the retry: %v", got)
	}
}

// The service died after the rename and before the mark.
func TestExistingStoreIsNotOverwritten(t *testing.T) {
	f := newStoresFixture(t, aliceSID)
	f.writeProfile()
	writeTestFile(t, filepath.Join(f.store(aliceSID), "units", "kept.service"), "kept")
	for range 2 {
		f.mustStart(aliceSID, protocol.LevelBackground)
		f.restart()
	}
	if got := readTree(t, f.store(aliceSID)); f.runs != 0 || !maps.Equal(got, map[string]string{"units/kept.service": "kept"}) {
		t.Fatalf("%d runs left %v", f.runs, got)
	}
}

func TestUpgradeListIsWrittenOnce(t *testing.T) {
	f := newStoresFixture(t, aliceSID)
	f.scanErr = errors.New("the directory cannot be listed")
	if err := f.LoadUpgradeList(); err == nil {
		t.Fatal("a failed scan was accepted")
	}
	if _, err := os.Stat(filepath.Join(f.root, UpgradeListName)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a failed scan wrote a list: %v", err)
	}
	for _, sid := range []string{aliceSID, bobSID} {
		if _, err := f.start(sid, protocol.LevelBackground); err == nil {
			t.Fatalf("background of %s started without a list", sid)
		}
	}
	// A lingering account may belong on the list; another account does not wait.
	if _, err := f.start(aliceSID, protocol.LevelSession); err == nil {
		t.Fatal("session of a lingering account started without a list")
	}
	if dir := f.mustStart(bobSID, protocol.LevelSession); dir != filepath.Join(f.profile, "winunitd") {
		t.Fatalf("session of bob in %s", dir)
	}

	// Nobody lingers at the upgrade: that is a list too.
	f.scanErr = nil
	if err := os.RemoveAll(filepath.Join(f.root, "linger")); err != nil {
		t.Fatal(err)
	}
	if err := f.LoadUpgradeList(); err != nil {
		t.Fatal(err)
	}
	f.setLinger(aliceSID, "{}")
	f.restart()
	f.writeProfile()
	f.mustStart(aliceSID, protocol.LevelBackground)
	if got := readTree(t, f.store(aliceSID)); f.runs != 0 || len(got) != 0 {
		t.Fatalf("linger enabled later copied %v", got)
	}

	// A list that cannot be read is not replaced.
	writeTestFile(t, filepath.Join(f.root, UpgradeListName), "{")
	f.restart()
	if _, err := f.start(aliceSID, protocol.LevelBackground); err == nil {
		t.Fatal("started with a broken list")
	}
	if data, _ := os.ReadFile(filepath.Join(f.root, UpgradeListName)); string(data) != "{" {
		t.Fatalf("a broken list was replaced: %q", data)
	}
}

// One broken record does not hold up the other accounts, and its own account
// still gets its units once the record is repaired.
func TestBrokenLingerRecordIsOnTheUpgradeList(t *testing.T) {
	f := newStoresFixture(t, bobSID)
	f.setLinger(aliceSID, "{")
	f.setLinger(".linger-123", "a write that was cut short")
	f.writeProfile()
	if err := f.LoadUpgradeList(); err != nil {
		t.Fatal(err)
	}
	f.setLinger(aliceSID, "{}")
	f.restart()
	f.mustStart(aliceSID, protocol.LevelBackground)
	if got := readTree(t, f.store(aliceSID)); !maps.Equal(got, aliceUnits) {
		t.Fatalf("copied %v", got)
	}
}

// Linger was disabled after the upgrade, so only the list tells that the units
// in the profile have moved to the background level.
func TestSessionWaitsForAnUnreadableUpgradeList(t *testing.T) {
	f := newStoresFixture(t)
	writeTestFile(t, filepath.Join(f.root, UpgradeListName), "{")
	if dir, err := f.start(aliceSID, protocol.LevelSession); err == nil {
		t.Fatalf("session started in %s", dir)
	}
	if _, err := f.UnitFilesPresent(&UserToken{Info: UserInfo{SID: aliceSID, LocalAppData: f.profile}}); err == nil {
		t.Fatal("the probe looked for unit files without knowing where")
	}
}

// A failed installation returned to a release without levels, which changed the
// units in the profile before the next attempt.
func TestStoresSetAsideAreCopiedAfresh(t *testing.T) {
	f := newStoresFixture(t, aliceSID)
	f.writeProfile()
	f.mustStart(aliceSID, protocol.LevelBackground)
	for _, suffix := range []string{"rolled-back-1", "rolled-back-2"} { // the second finds nothing
		if err := SetUserStoresAside(f.root, suffix); err != nil {
			t.Fatal(err)
		}
	}
	want := maps.Clone(aliceUnits)
	want["units/later.service"] = "later"
	writeTestFile(t, filepath.Join(f.profile, "winunitd", "units", "later.service"), "later")
	f.restart()
	f.mustStart(aliceSID, protocol.LevelBackground)
	if got := readTree(t, f.store(aliceSID)); !maps.Equal(got, want) {
		t.Fatalf("copied %v", got)
	}
	aside := filepath.Join(f.root, UserStoresDir+".rolled-back-1", aliceSID, "background")
	if got := readTree(t, aside); !maps.Equal(got, aliceUnits) {
		t.Fatalf("the stores set aside hold %v", got)
	}
}

// The rollback could rename the list and not the stores. The old release then
// changed the units in the profile.
func TestInterruptedSetAsideIsFinishedFirst(t *testing.T) {
	f := newStoresFixture(t, aliceSID)
	f.writeProfile()
	f.mustStart(aliceSID, protocol.LevelBackground)
	inTheWay := filepath.Join(f.root, UserStoresDir+".rolled-back-1")
	writeTestFile(t, filepath.Join(inTheWay, "file"), "")
	if err := SetUserStoresAside(f.root, "rolled-back-1"); err == nil {
		t.Fatal("the stores were renamed over another directory")
	}
	want := maps.Clone(aliceUnits)
	want["units/later.service"] = "later"
	writeTestFile(t, filepath.Join(f.profile, "winunitd", "units", "later.service"), "later")

	f.restart()
	for _, level := range []protocol.Level{protocol.LevelBackground, protocol.LevelSession, protocol.LevelSessionAdmin} {
		if _, err := f.start(aliceSID, level); err == nil {
			t.Errorf("%s started beside stores that are to be set aside", level)
		}
	}
	if err := os.RemoveAll(inTheWay); err != nil {
		t.Fatal(err)
	}
	f.mustStart(aliceSID, protocol.LevelSessionAdmin)
	f.mustStart(aliceSID, protocol.LevelBackground)
	if got := readTree(t, f.store(aliceSID)); !maps.Equal(got, want) {
		t.Fatalf("copied %v", got)
	}
}

func TestLevelsHaveTheirOwnDirectories(t *testing.T) {
	f := newStoresFixture(t, aliceSID)
	for _, c := range []struct {
		sid   string
		level protocol.Level
		want  string
	}{
		{aliceSID, protocol.LevelSession, filepath.Join(f.profile, "winunitd-session")},
		{bobSID, protocol.LevelSession, filepath.Join(f.profile, "winunitd")},
		{aliceSID, protocol.LevelSessionAdmin, filepath.Join(f.root, UserStoresDir, aliceSID, "session-admin")},
		{bobSID, protocol.LevelBackground, f.store(bobSID)},
	} {
		if dir := f.mustStart(c.sid, c.level); dir != c.want {
			t.Errorf("%s of %s in %s, want %s", c.level, c.sid, dir, c.want)
		}
	}
	if f.runs != 0 {
		t.Fatalf("%d copy runs", f.runs)
	}
	f.fullRights = func(*UserToken) (bool, error) { return false, nil }
	if _, err := f.start(aliceSID, protocol.LevelSessionAdmin); err == nil {
		t.Fatal("session-admin without Administrators enabled got a store")
	}
}

func TestCopyUnitsSources(t *testing.T) {
	// An account that never had units has nothing to copy.
	if err := copyUnits(filepath.Join(t.TempDir(), "winunitd"), t.TempDir()); err != nil {
		t.Fatalf("no source: %v", err)
	}
	// Anything there that cannot be read as what it should be is an error.
	for name, spoil := range map[string]func(source string) error{
		"a file for units": func(source string) error {
			return os.WriteFile(filepath.Join(source, "units"), nil, 0o644)
		},
		"a linked unit": func(source string) error {
			if err := os.Mkdir(filepath.Join(source, "units"), 0o755); err != nil {
				return err
			}
			outside := filepath.Join(source, "outside")
			return errors.Join(os.WriteFile(outside, nil, 0o644), os.Symlink(outside, filepath.Join(source, "units", "a.service")))
		},
		"linked timer state": func(source string) error {
			outside := filepath.Join(source, "outside")
			return errors.Join(os.Mkdir(outside, 0o755), os.Mkdir(filepath.Join(source, "runtime"), 0o755),
				os.Symlink(outside, filepath.Join(source, "runtime", "timers")))
		},
	} {
		source := t.TempDir()
		err := spoil(source)
		if errors.Is(err, errNoSymlinks) {
			t.Logf("%s: not tested: %v", name, err)
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := copyUnits(source, t.TempDir()); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
