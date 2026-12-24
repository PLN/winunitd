//go:build !windows

package runtime

func SetHeadlessUserWorkingDirectory(profile string) error { return nil }
