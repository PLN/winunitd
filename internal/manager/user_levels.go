package manager

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/PLN/winunitd/internal/protocol"
)

// UserLevelPolicy is the machine policy user-levels.json: the accounts that an
// administrator allows a manager with full rights in their session, the level
// session-admin. The other levels are granted elsewhere. The zero value allows
// nobody.
type UserLevelPolicy struct {
	path string

	mu       sync.Mutex
	accounts map[string]bool // replaced, never changed
	err      string
}

// OpenUserLevelPolicy reads the policy for a starting service. An unusable file
// allows nobody; LastError says why.
func OpenUserLevelPolicy(path string) *UserLevelPolicy {
	p := &UserLevelPolicy{path: path}
	p.Refresh()
	return p
}

// Refresh reads the file again and reports whether the allowed accounts
// changed. An unusable file leaves them as they were; a missing one allows
// nobody. It reads outside the lock, so one caller at a time.
func (p *UserLevelPolicy) Refresh() (changed bool, err error) {
	accounts, err := loadUserLevels(p.path)
	return p.apply(accounts, err), err
}

func (p *UserLevelPolicy) apply(accounts map[string]bool, err error) (changed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err = cutText(waitFailMessage(err), maxAdmissionErrorBytes)
	if err != nil || maps.Equal(accounts, p.accounts) {
		return false
	}
	p.accounts = accounts
	return true
}

// AllowsSessionAdmin reports whether the account may have the level
// session-admin.
func (p *UserLevelPolicy) AllowsSessionAdmin(sid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.accounts[sid]
}

// Accounts lists the allowed accounts in a fixed order.
func (p *UserLevelPolicy) Accounts() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Sorted(maps.Keys(p.accounts))
}

// LastError is why the last read failed, for status; empty when it did not.
func (p *UserLevelPolicy) LastError() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

func loadUserLevels(path string) (map[string]bool, error) {
	data, err := readPolicyFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return parseUserLevels(data)
}

func parseUserLevels(data []byte) (map[string]bool, error) {
	var p struct {
		// Pointers tell a missing list or a null from an empty one.
		Users *map[string]*[]string `json:"users"`
	}
	if err := decodePolicy(data, &p, "users"); err != nil {
		return nil, fmt.Errorf("invalid user levels policy: %w", err)
	}
	if p.Users == nil {
		return nil, fmt.Errorf("invalid user levels policy: no \"users\" object")
	}
	accounts := make(map[string]bool, len(*p.Users))
	for sid, levels := range *p.Users {
		// ValidSID overlooks surrounding space; such a key matches no account.
		if !protocol.ValidSID(sid) || strings.TrimSpace(sid) != sid {
			return nil, fmt.Errorf("invalid user levels SID %q", sid)
		}
		if levels == nil {
			return nil, fmt.Errorf("user levels of %s are null, not a list", sid)
		}
		for _, level := range *levels {
			if level != string(protocol.LevelSessionAdmin) {
				return nil, fmt.Errorf("invalid user level %q for %s: only %s is granted here", level, sid, protocol.LevelSessionAdmin)
			}
			if accounts[sid] {
				return nil, fmt.Errorf("duplicate user level %q for %s", level, sid)
			}
			accounts[sid] = true
		}
	}
	return accounts, nil
}
