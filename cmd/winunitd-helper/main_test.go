package main

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// Every User= unit runs two of these processes. crypto/rand, which go-winio,
// net/http and the daemon's packages import, adds a 32 MB buffer to each.
func TestDependencies(t *testing.T) {
	cmd := exec.Command("go", "list", "-deps", ".")
	cmd.Env = append(os.Environ(), "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	own := []string{"github.com/PLN/winunitd/cmd/winunitd-helper", "github.com/PLN/winunitd/internal/helper"}
	deps := strings.Fields(string(out))
	if !slices.Contains(deps, own[1]) {
		t.Fatalf("unexpected dependency list: %q", deps)
	}
	for _, dep := range deps {
		root, _, _ := strings.Cut(dep, "/")
		switch {
		case slices.Contains(own, dep), strings.HasPrefix(dep, "golang.org/x/sys/"):
		case root == "crypto", strings.Contains(root, "."):
			t.Errorf("winunitd-helper links %s", dep)
		}
	}
}
