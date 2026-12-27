package runtime

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/PLN/winunitd/internal/unit"
)

const (
	storeCopyFlag = "--copy-units-to"
	copyErrorName = "copy-error.txt"
)

// StoreCopyArgs recognizes the command line of the one-time copy run:
// --user-manager SID --copy-units-to DIR, exactly as UserStores starts it.
func StoreCopyArgs(args []string) (sid, dir string, ok bool) {
	if len(args) != 4 || args[0] != userManagerFlag || args[2] != storeCopyFlag {
		return "", "", false
	}
	return args[1], args[3], true
}

// CopyUserStore is the one-time copy run. As the account sid, with its profile
// loaded, it copies the account's units into the empty directory dir. A failure
// is also left in dir, where the service reads it.
func CopyUserStore(sid, dir string) error {
	err := copyOwnUnits(sid, dir)
	if err != nil {
		text := err.Error()
		if len(text) > maxCopyErrorBytes {
			text = text[:maxCopyErrorBytes]
		}
		err = errors.Join(err, os.WriteFile(filepath.Join(dir, copyErrorName), []byte(text), 0o644))
	}
	return err
}

func copyOwnUnits(sid, dir string) error {
	info, err := CurrentUserInfo()
	if err != nil {
		return fmt.Errorf("identity: %w", err)
	}
	if info.SID != sid {
		return fmt.Errorf("running as %s, not %s", info.SID, sid)
	}
	// Without the account's own profile its units would look absent.
	if err := requireOwnProfile(); err != nil {
		return err
	}
	if _, err := os.Stat(info.LocalAppData); err != nil {
		return fmt.Errorf("local application data: %w", err)
	}
	return copyUnits(filepath.Join(info.LocalAppData, profileStoreName), dir)
}

// copyUnits copies what a manager starts its units from: the unit files, the
// enablement records and the timer state. It takes the entries that a manager
// reads and leaves the others, such as journals, where they are. A directory
// that is not there holds nothing; anything it cannot read is an error.
func copyUnits(source, target string) error {
	if _, err := sourceEntries(source); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	isUnit := func(name string) bool {
		_, err := unit.KindFromName(name)
		return err == nil
	}
	if err := copyFiles(source, target, "units", isUnit); err != nil {
		return err
	}
	// An enablement record may name its unit without the type suffix.
	isRecord := func(name string) bool { return isUnit(unit.NormalizeName(name)) }
	targets, err := sourceEntries(filepath.Join(source, "enabled"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, e := range targets {
		if !e.IsDir() {
			continue
		}
		if err := copyFiles(source, target, filepath.Join("enabled", e.Name()), isRecord); err != nil {
			return err
		}
	}
	if _, err := sourceEntries(filepath.Join(source, "runtime")); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return copyFiles(source, target, filepath.Join("runtime", "timers"), func(name string) bool {
		return strings.EqualFold(filepath.Ext(name), ".json")
	})
}

func copyFiles(source, target, dir string, wanted func(name string) bool) error {
	entries, err := sourceEntries(filepath.Join(source, dir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(target, dir), 0o755); err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !wanted(e.Name()) {
			continue
		}
		if err := copyFile(filepath.Join(source, dir, e.Name()), filepath.Join(target, dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// sourceEntries lists a directory itself, never the target of a link.
func sourceEntries(path string) ([]os.DirEntry, error) {
	f, err := openSource(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", path)
	}
	return f.ReadDir(-1)
}

func copyFile(source, target string) error {
	in, err := openSource(source)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", source)
	}
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if err := errors.Join(err, out.Close()); err != nil {
		return fmt.Errorf("copy %s: %w", source, err)
	}
	return nil
}
