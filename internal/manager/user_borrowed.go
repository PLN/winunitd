package manager

import (
	"errors"
	"fmt"

	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
)

// A background manager logs on by itself. When that fails, as it does for a
// domain account without its controller, and the account is signed in, it runs on
// a copy of that sign-in's token. Windows leaves such a manager running after the
// sign-out, with a logon that has ended: the host stops it then, also while the
// account lingers, and the next pass tries a logon of its own again.

// backgroundToken returns the token for one start of a background manager and
// makes the start depend on the sign-in it borrows, if any.
func (h *UserHost) backgroundToken(start *userStart, rec runtime.LingerRecord) (*runtime.UserToken, error) {
	tok, logonErr := h.cfg.LingerToken(rec)
	if logonErr == nil || h.cfg.BorrowToken == nil {
		return tok, logonErr
	}
	// Known before the token is taken: one that signs in again meanwhile is
	// another sign-in, and so is not the lender.
	known := make(map[*userSignIn]bool)
	h.mu.Lock()
	for _, signIn := range h.sessions {
		if signIn.sid == rec.SID {
			known[signIn] = true
		}
	}
	h.mu.Unlock()
	if len(known) == 0 {
		return tok, logonErr
	}
	if tok != nil {
		if err := h.cfg.CloseToken(tok); err != nil {
			return tok, errors.Join(logonErr, err)
		}
	}
	tok, err := h.cfg.BorrowToken(rec.SID)
	if err != nil {
		return tok, fmt.Errorf("%w; no sign-in to borrow: %w", logonErr, err)
	}
	h.mu.Lock()
	lender := h.sessions[tok.SessionID]
	if known[lender] {
		start.signIn = lender
	}
	h.mu.Unlock()
	if !known[lender] {
		return tok, fmt.Errorf("%w; session %d, whose sign-in was to be borrowed, signed out", logonErr, tok.SessionID)
	}
	h.cfg.Logf("%s borrows the sign-in of session %d: %v", start.key, lender.session, logonErr)
	return tok, nil
}

// wakeBackground tries a background manager that waits for a logon once more
// after a new sign-in. That does not shorten the delay after this try, and one
// that waits after a crash is left alone: a sign-in does not help it.
func (h *UserHost) wakeBackground(signIn *userSignIn) {
	key := userKey{signIn.sid, protocol.LevelBackground}
	h.mu.Lock()
	inst := h.managers[key]
	rec, lingering := h.lingerRecords[signIn.sid]
	wake := lingering && inst != nil && inst.proc == nil && inst.code == protocol.LevelCodeLogonFailed && !h.startingLocked(key)
	if wake {
		inst.nextStart = h.cfg.Now()
		h.levelsChangedLocked()
	}
	h.mu.Unlock()
	if !wake {
		return
	}
	work, err := h.acceptNativeUserWork()
	if err != nil {
		return // the next pass tries it
	}
	if err := h.startLingerAccepted(rec, work); err != nil && !quietStartError(err) {
		h.cfg.Logf("start user manager %s: %v", key, err)
	}
}
