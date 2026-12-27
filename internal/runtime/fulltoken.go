package runtime

import (
	"errors"
	"fmt"
	"strings"
)

// ErrNoFullRights is the answer of QueryFullUserToken for an account that has
// no token with Administrators enabled in the session, such as a standard
// user. Trying again helps only after a new sign-in.
var ErrNoFullRights = errors.New("the account has no full administrator rights in this session")

// fullToken returns a token of the account sid in session id that has
// Administrators enabled: a copy of the session's own token when that has it,
// else of the full token linked to it. The copy stays in the session. A
// non-nil token returned with an error holds handles that could not be closed.
func (api sessionLogonAPI) fullToken(id uint32, sid string) (*UserToken, error) {
	owner := &UserToken{SessionID: id}
	tok, err := finishTokenAcquisition(owner, api.prepareFull(owner, sid))
	if err != nil {
		err = failClosed(id, err)
	}
	return tok, err
}

// prepareFull makes owner's native token. Every handle it obtains is owned by
// owner.
func (api sessionLogonAPI) prepareFull(owner *UserToken, sid string) error {
	use, err := api.token(owner.SessionID)
	if err != nil {
		return err
	}
	owner.cleanup = append(owner.cleanup, use)
	// First of all: what follows says something about the expected account only.
	got, err := api.userSID(use)
	if err != nil {
		return fmt.Errorf("token user: %w", err)
	}
	if !strings.EqualFold(got, sid) {
		return fmt.Errorf("the session is not signed in as %s", sid)
	}
	full, err := api.administrators(use)
	if err != nil {
		return fmt.Errorf("token groups: %w", err)
	}
	if !full {
		filtered, err := api.filtered(use)
		if err != nil {
			return fmt.Errorf("elevation type: %w", err)
		}
		if !filtered {
			return ErrNoFullRights // no token is linked to this one
		}
		linked, err := api.linked(use)
		if linked != nil {
			owner.cleanup = append(owner.cleanup, linked)
		}
		if err != nil {
			return fmt.Errorf("linked token: %w", err)
		}
		// Windows also splits the token of some accounts that are no
		// administrators, such as Backup Operators.
		if full, err = api.administrators(linked); err != nil {
			return fmt.Errorf("linked token groups: %w", err)
		}
		if !full {
			return ErrNoFullRights
		}
		use = linked
	}
	primary, err := api.duplicate(use)
	if primary != nil {
		owner.native = primary
	}
	if err != nil {
		return fmt.Errorf("duplicate: %w", err)
	}
	if owner.Info, err = api.info(primary); err != nil {
		return fmt.Errorf("token identity: %w", err)
	}
	if !strings.EqualFold(owner.Info.SID, sid) {
		return fmt.Errorf("the full token belongs to %s, not to %s", owner.Info.SID, sid)
	}
	return nil
}
