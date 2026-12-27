//go:build !windows

package runtime

import "fmt"

// QueryUserToken always fails closed off Windows. P1 has no stored-credential
// or alternate-logon fallback.
func QueryUserToken(sessionID uint32) (*UserToken, error) {
	return nil, failClosed(sessionID, fmt.Errorf("WTSQueryUserToken is only available on Windows"))
}

// QueryFullUserToken always fails closed off Windows.
func QueryFullUserToken(sessionID uint32, _ string) (*UserToken, error) {
	return nil, failClosed(sessionID, fmt.Errorf("WTSQueryUserToken is only available on Windows"))
}

// BorrowSessionToken always fails closed off Windows.
func BorrowSessionToken(string) (*UserToken, error) {
	return nil, fmt.Errorf("%w: WTSQueryUserToken is only available on Windows", ErrNoUserToken)
}

// CurrentUserInfo is only available on Windows.
func CurrentUserInfo() (UserInfo, error) {
	return UserInfo{}, fmt.Errorf("current user info is only available on Windows")
}
