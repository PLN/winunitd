//go:build !windows

package runtime

import "fmt"

func UserUnitFilesPresent(user *UserToken) (bool, error) {
	return userUnitFilesIn(user, profileStoreName)
}

func userUnitFilesIn(*UserToken, string) (bool, error) {
	return false, fmt.Errorf("user unit admission requires a Windows token")
}
