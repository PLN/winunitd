// Package helper implements winunitd-helper.exe, the program behind the two
// small processes that every User= unit and headless user manager needs. It is
// separate from the daemon to save memory: crypto/rand alone gives each process
// that links it a 32 MB buffer. Keep crypto, networking and the daemon's own
// packages out of its imports; TestDependencies in cmd/winunitd-helper checks.
package helper

import (
	"fmt"
	"io"
	"time"
)

// Program is the file name. It is installed beside winunitd.exe.
const Program = "winunitd-helper.exe"

const (
	// DesktopFlag, followed by a SID and a window station name, creates a
	// private window station and desktop as SYSTEM and holds them.
	DesktopFlag = "--user-desktop-helper"
	// ProfileKeeperFlag does nothing until the process is killed. Started with
	// a Windows-owned profile, the process keeps that profile loaded.
	ProfileKeeperFlag = "--profile-keeper"
)

// DesktopPrefix starts the name of every private window station; 32 lowercase
// hexadecimal digits follow.
const DesktopPrefix = "winunitd-headless-"

// Run is the program. In either mode it returns only on a failure; the manager
// ends the process through its job.
func Run(args []string, stdout, stderr io.Writer) int {
	switch {
	case len(args) == 3 && args[0] == DesktopFlag:
		if err := serveDesktop(args[1], args[2], stdout); err != nil {
			fmt.Fprintf(stderr, "winunitd-helper: desktop helper: %v\n", err)
			return 1
		}
		return 0
	case len(args) == 1 && args[0] == ProfileKeeperFlag:
		hold()
		return 0
	}
	fmt.Fprintln(stderr, "winunitd-helper: invalid arguments; winunitd.exe starts this program for User= units and headless user managers")
	return 2
}

func hold() {
	for {
		time.Sleep(time.Hour)
	}
}
