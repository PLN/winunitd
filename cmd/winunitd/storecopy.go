package main

import (
	"fmt"
	"io"

	"github.com/PLN/winunitd/internal/runtime"
)

// runStoreCopy is the one-time run that copies an account's units into its
// background store. The service starts it as the account; ok is false for
// every other command line.
func runStoreCopy(args []string, stderr io.Writer) (code int, ok bool) {
	sid, dir, ok := runtime.StoreCopyArgs(args)
	if !ok {
		return 0, false
	}
	if err := runtime.CopyUserStore(sid, dir); err != nil {
		fmt.Fprintf(stderr, "winunitd: copy units: %v\n", err)
		return 1, true
	}
	return 0, true
}
