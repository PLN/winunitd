//go:build windows

package runtime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/PLN/winunitd/internal/helper"
	"golang.org/x/sys/windows"
)

// The profile may first be created by CreateProcessWithTokenW, so a headless
// manager selects its working directory after Windows has loaded that profile.
func SetHeadlessUserWorkingDirectory(profile string) error {
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil {
		return err
	}
	if session == 0 {
		return os.Chdir(profile)
	}
	return nil
}

// findHelper returns the path of the helper program. The native tests replace
// it, because their test binary serves the helper's modes itself.
var findHelper = installedHelper

// installedHelper requires the helper program beside the running executable.
func installedHelper() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("helper program: %w", err)
	}
	path := filepath.Join(filepath.Dir(exe), helper.Program)
	if _, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("helper program: %w", err)
	}
	return path, nil
}

func startUserDesktop(spec UserManagerSpec, helperExe string) (*userDesktopLease, string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, "", err
	}
	name := helper.DesktopPrefix + hex.EncodeToString(nonce[:])
	proc, err := NewLauncher(spec.Daemon).Start(context.Background(), StartSpec{
		Unit: "user-desktop-helper",
		Argv: []string{helperExe, helper.DesktopFlag, spec.SID, name},
	})
	if proc == nil {
		return nil, "", err
	}
	lease := &userDesktopLease{helper: proc}
	if err != nil {
		return lease, "", err
	}
	path := name + `\default`
	if err := lease.readReady(path+"\n", 5*time.Second); err != nil {
		return lease, "", err
	}
	return lease, path, nil
}
