//go:build !windows

package runtime

import "errors"

// AdministratorsEnabled is only available on Windows.
func AdministratorsEnabled() (bool, error) {
	return false, errors.New("the rights of a user manager are only available on Windows")
}

// CheckProtectedDir is only available on Windows.
func CheckProtectedDir(string) error {
	return errors.New("protected directories are only available on Windows")
}
