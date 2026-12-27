//go:build windows

package runtime

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

const protectedDirSDDL = "O:BAD:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)S:(ML;OICI;NW;;;HI)"

func TestProtectedDirectoryDescriptor(t *testing.T) {
	const alice = "S-1-5-21-1-2-3-1001"
	for name, tc := range map[string]struct{ sddl, want string }{
		"protected":             {protectedDirSDDL, ""},
		"account may read":      {"O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FR;;;" + alice + ")S:(ML;OICI;NW;;;HI)", ""},
		"account owns it":       {"O:" + alice + "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)S:(ML;OICI;NW;;;HI)", "its owner is " + alice},
		"account may write":     {"O:BAD:P(A;OICI;FA;;;BA)(A;;0x2;;;" + alice + ")S:(ML;OICI;NW;;;HI)", alice + " may write"},
		"creators get access":   {"O:BAD:P(A;OICI;FA;;;BA)(A;OICIIO;FA;;;CO)S:(ML;OICI;NW;;;HI)", "S-1-3-0 may write"},
		"no access list":        {"O:BAS:(ML;OICI;NW;;;HI)", "no access list"},
		"no label":              {"O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)", "high mandatory label"},
		"medium label":          {"O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)S:(ML;OICI;NW;;;ME)", "high mandatory label"},
		"label stays behind":    {"O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)S:(ML;;NW;;;HI)", "high mandatory label"},
		"label for others only": {"O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)S:(ML;OICIIO;NW;;;HI)", "high mandatory label"},
	} {
		t.Run(name, func(t *testing.T) {
			sd, err := windows.SecurityDescriptorFromString(tc.sddl)
			if err != nil {
				t.Fatal(err)
			}
			checkRefusal(t, checkProtectedDescriptor(sd), tc.want)
		})
	}
}

func checkRefusal(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
		t.Errorf("check = %v, want %q", err, want)
	}
}

func TestCheckProtectedDirRefusesOtherObjects(t *testing.T) {
	dir := t.TempDir()
	target, file, link := filepath.Join(dir, "target"), filepath.Join(dir, "file"), filepath.Join(dir, "link")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cmd", "/d", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v: %s", err, out)
	}
	checkRefusal(t, CheckProtectedDir(filepath.Join(dir, "missing")), "cannot open it")
	checkRefusal(t, CheckProtectedDir(file), "not a directory")
	checkRefusal(t, CheckProtectedDir(link), "reparse point")
}

func TestCheckProtectedDirAcceptsAProtectedOne(t *testing.T) {
	if enabled, err := AdministratorsEnabled(); err != nil || !enabled {
		t.Skipf("needs a process with Administrators enabled to protect a directory (enabled=%t, %v)", enabled, err)
	}
	target := t.TempDir()
	sd, err := windows.SecurityDescriptorFromString(protectedDirSDDL)
	if err != nil {
		t.Fatal(err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	label, _, err := sd.SACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(target, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|
		windows.PROTECTED_DACL_SECURITY_INFORMATION|windows.LABEL_SECURITY_INFORMATION, owner, nil, dacl, label); err != nil {
		t.Fatal(err)
	}
	checkRefusal(t, CheckProtectedDir(target), "")
}
