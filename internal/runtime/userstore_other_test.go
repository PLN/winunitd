//go:build !windows

package runtime

import "errors"

var errNoSymlinks = errors.New("never returned: symbolic links need no privilege")
