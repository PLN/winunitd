//go:build !windows

package manager

import "os"

func policyFileTrusted(*os.File) error { return nil }
