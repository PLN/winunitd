// Command winunitd-helper is started by winunitd.exe only; see internal/helper.
package main

import (
	"os"

	"github.com/PLN/winunitd/internal/helper"
)

func main() {
	os.Exit(helper.Run(os.Args[1:], os.Stdout, os.Stderr))
}
