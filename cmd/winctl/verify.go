package main

import (
	"fmt"
	"io"
	"path/filepath"

	"github.com/PLN/winunitd/internal/unit"
)

func runVerify(paths []string, userScope bool, stdout, stderr io.Writer) int {
	if len(paths) == 0 {
		fmt.Fprintln(stderr, "winctl verify: unit file path required")
		fmt.Fprint(stderr, verifyUsage)
		return 2
	}

	failed := false
	for _, p := range paths {
		rep := unit.VerifyPath(p)
		if !rep.HasError() {
			rep.Issues = append(rep.Issues, unit.UserScopeIssues(rep.Unit, userScope)...)
			rep.Issues = append(rep.Issues, unit.RegistryScopeIssues(rep.Unit, userScope)...)
			rep.Issues = append(rep.Issues, unit.EventLogScopeIssues(rep.Unit, userScope)...)
			rep.Issues = append(rep.Issues, unit.TimerTargetIssues(p, rep.Unit, userScope)...)
		}
		for _, iss := range rep.Issues {
			fmt.Fprintln(stderr, iss.String())
		}
		if rep.HasError() {
			failed = true
			continue
		}
		name := filepath.Base(p)
		if name == "" || name == "." {
			name = p
		}
		fmt.Fprintf(stdout, "%s: verified\n", name)
	}
	if failed {
		return 1
	}
	return 0
}
