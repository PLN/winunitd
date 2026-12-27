package manager

import (
	"fmt"

	"github.com/PLN/winunitd/internal/protocol"
)

// userKey names one user manager: an account at one level.
type userKey struct {
	sid   string
	level protocol.Level
}

// String names the manager in logs and reports, and its operation gate.
func (k userKey) String() string { return fmt.Sprintf("%s (%s)", k.sid, k.level) }

// userSignIn is one sign-in to a session. Its address is its identity: a later
// sign-in to that session is another one, also when it is the same account's.
type userSignIn struct {
	session uint32
	sid     string
	// noUnits is whether the last look found no unit files, for a policy that
	// asks for them. Under h.mu.
	noUnits bool
	// noFullRights is set once Windows has no token with Administrators enabled
	// for it. Under h.mu.
	noFullRights bool
}

// uselessFor reports whether the sign-in is known not to give the level.
func (s *userSignIn) uselessFor(level protocol.Level) bool {
	return level == protocol.LevelSession && s.noUnits || level == protocol.LevelSessionAdmin && s.noFullRights
}

// userStart is one accepted attempt to start a manager. It ends with the grant
// or the sign-in it was accepted for, whatever else the account has or gets
// meanwhile. All under h.mu.
type userStart struct {
	key    userKey
	signIn *userSignIn // whose token it uses; nil while it has a logon of its own
	probed bool        // whether unit files were found, for a policy that asks for them
	// withdrawn is set once the start is no longer wanted. A grant that comes
	// back does not revive it.
	withdrawn bool
}
