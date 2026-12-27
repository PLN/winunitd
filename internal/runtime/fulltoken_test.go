package runtime

import (
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestFullToken(t *testing.T) {
	for _, tc := range []struct {
		name      string
		user      string // signed in to session 2; empty means nobody
		admin     []string
		filtered  bool
		linkedErr error
		infoSID   string
		want      string // the token that is copied
		wantIs    error
		wantErr   string
	}{
		{name: "session already has full rights", user: aliceSID, admin: []string{"session 2"}, want: "session 2"},
		{name: "filtered administrator", user: aliceSID, admin: []string{"linked 2"}, filtered: true, want: "linked 2"},
		{name: "standard user", user: aliceSID, wantIs: ErrNoFullRights},
		{name: "split token without Administrators", user: aliceSID, filtered: true, wantIs: ErrNoFullRights},
		{name: "nobody signed in", wantIs: ErrNoSessionUser},
		// Not ErrNoFullRights: that would speak about the wrong account.
		{name: "another account signed in", user: bobSID, wantErr: "the session is not signed in as " + aliceSID},
		{name: "linked token failure", user: aliceSID, filtered: true, linkedErr: errors.New("access denied"), wantErr: "linked token: access denied"},
		{name: "result of another account", user: aliceSID, admin: []string{"linked 2"}, filtered: true, infoSID: bobSID, wantErr: "the full token belongs to " + bobSID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeSessionAPI{users: map[uint32]string{}, filtered: map[uint32]bool{2: tc.filtered}, linkedErr: tc.linkedErr}
			if tc.user != "" {
				f.users[2] = tc.user
			}
			api := f.api()
			api.setSession = func(io.Closer) error { t.Error("the token was moved out of its session"); return nil }
			api.administrators = func(c io.Closer) (bool, error) { return slices.Contains(tc.admin, c.(*fakeHandle).name), nil }
			api.info = func(c io.Closer) (UserInfo, error) {
				if tc.infoSID != "" {
					return UserInfo{SID: tc.infoSID}, nil
				}
				return UserInfo{SID: c.(*fakeHandle).sid, Profile: "profile"}, nil
			}
			tok, err := api.fullToken(2, aliceSID)
			if tc.want == "" {
				if tok != nil || !errors.Is(err, ErrNoUserToken) {
					t.Fatalf("fullToken = %v, %v", tok, err)
				}
				if errors.Is(err, ErrNoFullRights) != (tc.wantIs == ErrNoFullRights) || tc.wantIs != nil && !errors.Is(err, tc.wantIs) || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %q", err)
				}
				f.allClosedBut(t)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(f.duplicated, []string{tc.want}) || tok.native.(*fakeHandle).name != "primary 2" {
				t.Fatalf("copied %v to %+v, want %s", f.duplicated, tok.native, tc.want)
			}
			if tok.SessionID != 2 || tok.Info.SID != aliceSID || tok.Info.Profile == "" {
				t.Fatalf("token %+v", tok)
			}
			f.allClosedBut(t, "primary 2")
		})
	}
}

// A handle that cannot be closed goes to the caller, never with a usable token.
func TestFullTokenKeepsAnUnclosedHandle(t *testing.T) {
	f := &fakeSessionAPI{users: map[uint32]string{2: aliceSID}, filtered: map[uint32]bool{2: true}, closeErr: map[string]error{"session 2": errors.New("close failed")}}
	api := f.api()
	api.administrators = func(c io.Closer) (bool, error) { return c.(*fakeHandle).name != "session 2", nil }
	api.info = func(c io.Closer) (UserInfo, error) { return UserInfo{SID: c.(*fakeHandle).sid}, nil }
	tok, err := api.fullToken(2, aliceSID)
	if tok == nil || tok.native != nil || err == nil {
		t.Fatalf("fullToken = %+v, %v", tok, err)
	}
	delete(f.closeErr, "session 2")
	if err := tok.Close(); err != nil {
		t.Fatal(err)
	}
	f.allClosedBut(t)
}
