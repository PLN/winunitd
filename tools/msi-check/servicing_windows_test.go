//go:build windows

package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/PLN/winunitd/internal/runtime"
	"github.com/PLN/winunitd/internal/winres"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"
)

func TestServiceCompletionRequiresPrepareWhileRollbackDoesNot(t *testing.T) {
	// Invalid directories would fail a real prepare. With no saved state,
	// rollback has nothing to undo and does not open SCM.
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	token := hex.EncodeToString(nonce[:])
	if err := serviceTransaction([]string{"service-rollback", `C:\Apps\Other`, `C:\Data\Other`, token}); err != nil {
		t.Fatalf("rollback without prepare: %v", err)
	}
	if err := serviceTransaction([]string{"service-complete", `C:\Apps\Other`, `C:\Data\Other`, token}); !os.IsNotExist(err) {
		t.Fatalf("completion without prepare must require its saved state: %v", err)
	}
}

func TestServiceTransactionRejectsUnboundToken(t *testing.T) {
	for _, token := range []string{"", "../state", "a", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"} {
		if err := serviceTransaction([]string{"service-rollback", `C:\Apps`, `C:\Data`, token}); err == nil {
			t.Fatal("accepted invalid transaction identity")
		}
	}
	if err := serviceTransaction([]string{"service-unknown", `C:\Apps`, `C:\Data`, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}); err == nil {
		t.Fatal("accepted unknown service operation")
	}
}

func TestProductServiceIdentity(t *testing.T) {
	install := `C:\Program Files\winunitd`
	data := `C:\ProgramData\winunitd`
	ok := mgr.Config{
		ServiceStartName: "LocalSystem",
		BinaryPathName:   `"C:\Program Files\winunitd\bin\winunitd.exe" --base-dir "C:\ProgramData\winunitd\."`,
	}
	if err := classifyService(modeRepair, factsFromConfig(ok), install, data); err != nil {
		t.Fatal(err)
	}
	authority := ok
	authority.ServiceStartName = `NT AUTHORITY\SYSTEM`
	if err := classifyService(modeRepair, factsFromConfig(authority), install, data); err != nil {
		t.Fatal(err)
	}
	betaLayout := ok
	betaLayout.BinaryPathName = `"C:\Program Files\winunitd\winunitd.exe" --base-dir "C:\ProgramData\winunitd\."`
	if err := classifyService(modeRepair, factsFromConfig(betaLayout), install, data); err == nil {
		t.Fatal("accepted a service image outside bin")
	}
	otherAccount := ok
	otherAccount.ServiceStartName = "NT AUTHORITY\\LocalService"
	if err := classifyService(modeRepair, factsFromConfig(otherAccount), install, data); err == nil {
		t.Fatal("accepted a non-LocalSystem service")
	}
}

func TestPayloadShareNoneDetectsLiveHandle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "winunitd.exe")
	if err := os.WriteFile(path, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	inUse, err := payloadInUse(path)
	if err != nil || inUse {
		t.Fatalf("idle file: inUse=%v err=%v", inUse, err)
	}
	missing, err := payloadInUse(filepath.Join(dir, "absent.exe"))
	if err != nil || missing {
		t.Fatalf("missing file: inUse=%v err=%v", missing, err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)
	inUse, err = payloadInUse(path)
	if err != nil || !inUse {
		t.Fatalf("held file: inUse=%v err=%v", inUse, err)
	}
	if _, err := payloadInUse(dir); err == nil {
		t.Fatal("directory accepted as a payload file")
	}
}

func TestRollbackSetsAsideOnlyWhatTheOldReleaseDoesNotKnow(t *testing.T) {
	check := func(what, installDir, dataDir string, want bool) {
		t.Helper()
		if got, err := rollbackSetsLevelsAside(installDir, dataDir); err != nil || got != want {
			t.Errorf("%s: %v %v, want %v", what, got, err, want)
		}
	}
	installed := func(release string) string {
		t.Helper()
		dir := t.TempDir()
		data, err := os.ReadFile(os.Args[0])
		if err != nil {
			t.Fatal(err)
		}
		exe := filepath.Join(dir, "bin", "winunitd.exe")
		if err := errors.Join(os.Mkdir(filepath.Dir(exe), 0o755), os.WriteFile(exe, data, 0o644)); err != nil {
			t.Fatal(err)
		}
		if release != "" {
			if err := winres.Stamp(exe, winres.Info{
				InternalName: "winunitd", OriginalFilename: "winunitd.exe", FileDescription: "test",
				Release: release, Company: "test", Product: "test", Copyright: "test",
			}); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	empty, used := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(used, runtime.UpgradeListName), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	check("first installation", t.TempDir(), empty, true)
	check("no manager over existing stores", t.TempDir(), used, false)
	for release, want := range map[string]bool{"": false, "0.6.5": true, "0.7.0-rc.1": false, "0.7.0": false, "1.0.0": false} {
		check("replaced manager "+release, installed(release), used, want)
	}
}
