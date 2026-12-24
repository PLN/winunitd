//go:build !windows

package runtime

// UserStopRequested has nothing to wait for off Windows.
func UserStopRequested() (<-chan struct{}, error) { return nil, nil }
