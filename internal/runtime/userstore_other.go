//go:build !windows

package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
)

var errStoreNeedsWindows = errors.New("user stores are only available on Windows")

func tokenHasFullRights(*UserToken) (bool, error) { return false, errStoreNeedsWindows }

func prepareStore(context.Context, string, string, string, bool) error { return errStoreNeedsWindows }

func requireOwnProfile() error { return nil }

func moveEntry(from, to string, _ bool) error { return os.Rename(from, to) }

// openSource opens path itself, never the target of a link.
func openSource(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("%s is a symbolic link", path)
	}
	return f, err
}
