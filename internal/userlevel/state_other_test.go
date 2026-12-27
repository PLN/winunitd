//go:build !windows

package userlevel

import (
	"os"
	"path/filepath"
	"testing"
)

func newTestStore(t *testing.T) (s *Store, sid string) {
	t.Helper()
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s, "S-1-5-21-1-2-3-1001"
}

// closeFile makes a file that this process may not read.
func closeFile(t *testing.T, dir, name string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	if err := os.WriteFile(filepath.Join(dir, name), nil, 0); err != nil {
		t.Fatal(err)
	}
}
