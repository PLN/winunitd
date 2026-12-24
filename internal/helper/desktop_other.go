//go:build !windows

package helper

import (
	"errors"
	"io"
)

func serveDesktop(sid, name string, stdout io.Writer) error {
	return errors.New("user desktop helper requires Windows SYSTEM")
}
