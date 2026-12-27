package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/userlevel"
)

const levelsUsage = `winctl levels — show the state of a user's levels

Usage:
  winctl levels [<user>]

A user can have up to three managers, one per level:
  background     full rights, outside any session, also with nobody signed in
  session        the rights of the user's session, while signed in
  session-admin  full rights in the user's session, while signed in

Without <user> (DOMAIN\name, name or SID) it shows the caller's own. A user can
read the state of the own account, an administrator of every account. Commands
reach a level with winctl --user[=<user>] --level=<level> <command>.
`

// extractLevelFlag pulls --level=<level> from anywhere in argv, as
// extractUserFlag does with --user.
func extractLevelFlag(args []string) (level protocol.Level, rest []string, err error) {
	rest = make([]string, 0, len(args))
	for _, a := range args {
		if a == "--level" {
			return "", nil, errors.New("--level needs a value: --level=background, --level=session or --level=session-admin")
		}
		value, ok := strings.CutPrefix(a, "--level=")
		if !ok {
			rest = append(rest, a)
			continue
		}
		parsed, err := protocol.ParseLevel(value)
		if err != nil {
			return "", nil, err
		}
		if level != "" && level != parsed {
			return "", nil, fmt.Errorf("conflicting --level=%s and --level=%s", level, parsed)
		}
		level = parsed
	}
	return level, rest, nil
}

// targetSID is the account of --user or --user=<user>. A SID is used as given;
// a name resolves on this machine once per command.
func (c *cli) targetSID() (string, error) {
	if c.userTargetSID != "" {
		return c.userTargetSID, nil
	}
	var sid string
	var err error
	switch {
	case c.userTarget == "":
		current := c.currentSID
		if current == nil {
			current = protocol.CurrentUserSID
		}
		sid, err = current()
	case protocol.ValidSID(c.userTarget):
		sid = c.userTarget
	default:
		lookup := c.lookupSID
		if lookup == nil {
			lookup = lookupUserSID
		}
		sid, err = lookup(c.userTarget)
	}
	if err != nil {
		return "", err
	}
	c.userTargetSID = sid
	return sid, nil
}

func (c *cli) levelTargetDial(ctx context.Context) (net.Conn, error) {
	sid, err := c.targetSID()
	if err != nil {
		return nil, err
	}
	dial := c.levelDial
	if dial == nil {
		dial = userlevel.Dial
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return dial(ctx, sid, c.level)
}

// levelHint is what the user can do about a level that is not there.
func levelHint(level protocol.Level, err error) string {
	switch {
	case errors.Is(err, userlevel.ErrLevelNotAllowed):
		switch level {
		case protocol.LevelBackground:
			return "an administrator allows it with winctl enable-linger <user>"
		case protocol.LevelSession:
			return "an administrator allows it in user-admission.json"
		default:
			return "an administrator allows it in user-levels.json"
		}
	case errors.Is(err, userlevel.ErrNotSignedIn):
		return "this level runs only while the user is signed in"
	case errors.Is(err, userlevel.ErrNoSuchLevel):
		return "session-admin needs a user who is an administrator"
	case errors.Is(err, userlevel.ErrLevelNotRunning):
		return "winctl levels shows when that changes"
	case errors.Is(err, userlevel.ErrCallerNotAllowed):
		return "a manager with full rights, and that of another user, needs an elevated terminal"
	case errors.Is(err, userlevel.ErrLevelsUnsupported):
		if level == "" {
			return "update winunitd"
		}
		return "update winunitd, or leave out --level"
	case errors.Is(err, userlevel.ErrAvailabilityUnknown):
		return "check that the winunitd service runs, and try again"
	}
	return ""
}

func (c *cli) levels(args []string) int {
	if c.user {
		fmt.Fprintln(c.stderr, "winctl levels: name the user as argument (do not use --user)")
		return 2
	}
	if len(args) > 1 || len(args) == 1 && strings.HasPrefix(args[0], "-") {
		fmt.Fprintf(c.stderr, "winctl levels: unexpected argument %q\n", args[len(args)-1])
		return 2
	}
	if len(args) == 1 {
		if c.userTarget = strings.TrimSpace(args[0]); c.userTarget == "" {
			fmt.Fprintln(c.stderr, "winctl levels: empty user name")
			return 2
		}
	}
	sid, err := c.targetSID()
	if err != nil {
		return c.rpcError(err)
	}
	read := c.levelStates
	if read == nil {
		read = userlevel.States
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	states, err := read(ctx, sid)
	if err != nil {
		return c.rpcError(withHint(err, levelHint("", err)))
	}
	fmt.Fprintf(c.stdout, "%-14s %-14s %s\n", "LEVEL", "STATE", "DETAIL")
	for _, s := range states {
		fmt.Fprintln(c.stdout, strings.TrimRight(fmt.Sprintf("%-14s %-14s %s", s.Level, s.State, levelDetail(s)), " "))
	}
	return 0
}

func withHint(err error, hint string) error {
	if hint == "" {
		return err
	}
	return fmt.Errorf("%w (%s)", err, hint)
}

// levelDetail is everything about a level but its name and state.
func levelDetail(s userlevel.LevelState) string {
	var parts []string
	add := func(format string, args ...any) { parts = append(parts, fmt.Sprintf(format, args...)) }
	switch {
	case s.Code != "" && s.Reason != "":
		add("%s: %s", s.Code, s.Reason)
	case s.Code != "" || s.Reason != "":
		add("%s", s.Code+s.Reason)
	}
	if !s.RetryAt.IsZero() {
		add("next try %s", localTime(s.RetryAt.Format(time.RFC3339Nano)))
	}
	if s.PID != 0 {
		add("pid %d", s.PID)
	}
	if s.Logon != "" {
		add("%s", managerLogon(s.Logon, s.LogonSession))
	}
	if s.FullRights != nil {
		add("%s", rights(*s.FullRights))
	}
	if s.InstanceID != "" {
		add("instance %s", s.InstanceID)
	}
	return strings.Join(parts, "; ")
}

func managerLogon(logon string, session uint32) string {
	if logon == protocol.LevelLogonSession {
		return fmt.Sprintf("logon of session %d", session)
	}
	return logon + " logon"
}

func rights(full bool) string {
	if full {
		return "full rights"
	}
	return "limited rights"
}
