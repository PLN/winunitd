//go:build windows

package helper

import (
	"io"
	"strings"
	"testing"
)

func TestDesktopNames(t *testing.T) {
	valid := DesktopPrefix + strings.Repeat("01ab", 8)
	if !validDesktopName(valid) {
		t.Fatal("valid generated name rejected")
	}
	for _, name := range []string{"", "WinSta0", valid + `\default`, strings.ToUpper(valid), valid + "00", DesktopPrefix + strings.Repeat("gg", 16)} {
		if validDesktopName(name) {
			t.Fatalf("invalid name accepted: %q", name)
		}
	}
}

func TestDesktopRequiresSYSTEM(t *testing.T) {
	if runningAsLocalSystem() {
		t.Skip("non-SYSTEM rejection test")
	}
	if err := serveDesktop("S-1-5-21-1-2-3-1001", DesktopPrefix+strings.Repeat("01", 16), io.Discard); err == nil {
		t.Fatal("non-SYSTEM caller opened helper desktop")
	}
}
