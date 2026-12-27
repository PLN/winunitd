//go:build !windows

package userlevel

import (
	"errors"
	"os"
)

// Access to the files is a matter of Windows; elsewhere there is no service.

func createDir(path, _ string) error { return os.Mkdir(path, 0o755) }

func createFile(path, _ string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
}

func openShared(path string) (*os.File, error) { return os.Open(path) }

func defaultDir() (string, error) {
	return "", errors.New("the winunitd service is only available on Windows")
}
