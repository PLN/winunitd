package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
)

// oldNameRetry is how often a manager of a level tries for the pipe name from
// before levels while it does not have it.
const oldNameRetry = 10 * time.Second

// oldName serves the pipe name from before levels beside the pipe of the
// manager's own level.
type oldName struct {
	mayTake func() bool // asked before each try
	listen  func() (net.Listener, error)
	serve   func(context.Context, net.Listener) error
	report  func(reason string)
	tried   chan struct{} // closed after the first try, before serving
}

// run takes the name when it is free and may be taken, and serves it until ctx
// ends. Nothing that fails here ends it earlier: the manager's own pipe does not
// depend on this name.
func (o oldName) run(ctx context.Context) error {
	last := ""
	for first := true; ; first = false {
		var lis net.Listener
		var err error
		may := o.mayTake()
		if may {
			lis, err = o.listen()
		}
		if first {
			close(o.tried)
		}
		if may {
			if err == nil {
				last = ""
				err = o.serve(ctx, lis)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if reason := fmt.Sprintf("the pipe name without a level is not served: %v", err); reason != last {
				last = reason
				o.report(reason)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(oldNameRetry):
		}
	}
}

// mayTakeOldName says whether a manager of level may serve the old name, or
// returns nil when it never may. Managers do not hand the name over, so the
// session manager leaves it alone unless the service says that the account has
// no background manager.
func mayTakeOldName(level protocol.Level, dataRoot, sid string) func() bool {
	switch level {
	case protocol.LevelBackground:
		return func() bool { return true }
	case protocol.LevelSession:
		return func() bool { return backgroundNotAllowed(dataRoot, sid) }
	}
	return nil
}

// backgroundNotAllowed reports whether the service's state file for sid says
// that the account may not have a background manager. A file that is missing or
// unusable does not say so.
func backgroundNotAllowed(dataRoot, sid string) bool {
	data, err := os.ReadFile(filepath.Join(dataRoot, "levels", sid+".json"))
	if err != nil {
		return false
	}
	var account protocol.AccountLevels
	if err := json.Unmarshal(data, &account); err != nil || account.SID != sid {
		return false
	}
	return account.Levels[protocol.LevelBackground].State == protocol.LevelStateNotAllowed
}
