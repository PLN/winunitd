package journal

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
)

const (
	crashFileName     = "crash.txt"
	crashPrevFileName = "crash.prev.txt"
)

// ArmCrashFile makes the Go runtime write the trace of a panic or fatal error
// of this process to <root>/daemon/crash.txt: a service has no standard error.
// When the previous run left a trace there, ArmCrashFile moves it to
// crash.prev.txt and returns what it says and where it is. A run that did not
// crash leaves the last trace alone. The text can come with an error.
func ArmCrashFile(root string) (previous string, err error) {
	root, err = filepath.Abs(root)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, DaemonDirName)
	path := filepath.Join(dir, crashFileName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := rejectSymlinkChain(root, dir); err != nil {
		return "", err
	}
	if err := protectDaemonPath(dir, true); err != nil {
		return "", err
	}
	f, err := openContained(root, path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	trace := make([]byte, 64<<10)
	n, err := f.ReadAt(trace, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	var moveErr error
	if n > 0 {
		name := crashPrevFileName
		_ = f.Close()
		if moveErr = os.Rename(path, filepath.Join(dir, crashPrevFileName)); moveErr != nil {
			name = crashFileName
		}
		previous = fmt.Sprintf("previous run crashed: %s; trace in %s", crashCause(trace[:n]), filepath.Join(DaemonDirName, name))
		if f, err = openContained(root, path); err != nil {
			return previous, errors.Join(moveErr, err)
		}
	}
	return previous, errors.Join(moveErr, debug.SetCrashOutput(f, debug.CrashOptions{}))
}

// crashCause is the line of a trace that says what happened. The runtime can
// print details before it.
func crashCause(trace []byte) string {
	first := ""
	for line := range bytes.Lines(trace) {
		line = bytes.TrimSpace(line)
		if bytes.HasPrefix(line, []byte("panic: ")) || bytes.HasPrefix(line, []byte("fatal error: ")) {
			first = string(line)
			break
		}
		if first == "" {
			first = string(line)
		}
	}
	return oneLine(first, MaxDaemonReasonBytes/2)
}
