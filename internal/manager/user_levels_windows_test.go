package manager

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestUserLevelPolicyRefusesAFileOthersCanWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "user-levels.json")
	if err := os.WriteFile(path, []byte(`{"users":{"`+testSIDA+`":["session-admin"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	p := OpenUserLevelPolicy(path)
	if p.AllowsSessionAdmin(testSIDA) || !strings.HasPrefix(p.LastError(), "policy file ") {
		t.Fatalf("accounts %v, error %q", p.Accounts(), p.LastError())
	}
}
