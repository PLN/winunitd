//go:build !windows

package userlevel

import "errors"

type windowsService struct{}

func (windowsService) Running(int) (bool, error) {
	return false, errors.New("the winunitd service is only available on Windows")
}
