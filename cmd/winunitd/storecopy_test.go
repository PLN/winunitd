package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The command line that the service uses reaches the copy, which refuses to
// run as another account and leaves the reason for the service.
func TestStoreCopyRunReportsItsFailure(t *testing.T) {
	dir := t.TempDir()
	if code := run([]string{"--user-manager", "S-1-5-21-1-2-3-1001", "--copy-units-to", dir}, io.Discard, io.Discard); code != 1 {
		t.Fatalf("exit code %d", code)
	}
	data, err := os.ReadFile(filepath.Join(dir, "copy-error.txt"))
	if err != nil || len(strings.TrimSpace(string(data))) == 0 {
		t.Fatalf("reason %q: %v", data, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("copied as another account: %v %v", entries, err)
	}
}
