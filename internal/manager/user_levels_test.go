package manager

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestUserLevelsParsing(t *testing.T) {
	accounts, err := parseUserLevels([]byte(`{"users":{"` + testSIDA + `":["session-admin"],"` + testSIDB + `":[]}}`))
	if err != nil || !accounts[testSIDA] || accounts[testSIDB] {
		t.Fatalf("accounts %v, %v", accounts, err)
	}
	for _, raw := range []string{
		``,
		`{"users":`,
		`{} {}`,
		`null`,
		`{}`,
		`{"users":null}`,
		`{"users":{"` + testSIDA + `":null}}`,
		`{"users":{"` + testSIDA + ` ":["session-admin"]}}`,
		`{"unknown":true}`,
		`{"mode":"explicit"}`,
		`{"Users":{}}`,
		`{"users":{},"users":{}}`,
		`{"users":{"invalid":["session-admin"]}}`,
		`{"users":{"` + testSIDA + `":"session-admin"}}`,
		`{"users":{"` + testSIDA + `":["background"]}}`,
		`{"users":{"` + testSIDA + `":["session"]}}`,
		`{"users":{"` + testSIDA + `":["Session-Admin"]}}`,
		`{"users":{"` + testSIDA + `":["session-admin","session-admin"]}}`,
		`{"users":{"` + testSIDA + `":["session-admin"],"` + testSIDA + `":[]}}`,
	} {
		if accounts, err := parseUserLevels([]byte(raw)); err == nil || accounts != nil {
			t.Errorf("accepted %s: %v", raw, accounts)
		}
	}
}

func TestUserLevelPolicyKeepsTheLastGoodFile(t *testing.T) {
	p := OpenUserLevelPolicy(filepath.Join(t.TempDir(), "user-levels.json"))
	if p.LastError() != "" || len(p.Accounts()) != 0 {
		t.Fatalf("missing file: accounts %v, error %q", p.Accounts(), p.LastError())
	}
	// read stands for one look at a file with this content.
	read := func(raw string) bool { return p.apply(parseUserLevels([]byte(raw))) }
	const bad = `{"users":{"` + testSIDB + `":["everything"]}}`

	if read(bad) || p.AllowsSessionAdmin(testSIDB) || p.LastError() == "" {
		t.Fatal("a bad file at the start allowed an account or hid its error")
	}
	good := `{"users":{"` + testSIDA + `":["session-admin"]}}`
	if !read(good) || !p.AllowsSessionAdmin(testSIDA) || p.LastError() != "" {
		t.Fatalf("good file: accounts %v, error %q", p.Accounts(), p.LastError())
	}
	if read(good) {
		t.Fatal("the same file counted as a change")
	}
	if read(bad) || !slices.Equal(p.Accounts(), []string{testSIDA}) || !strings.Contains(p.LastError(), "everything") {
		t.Fatalf("bad file: accounts %v, error %q", p.Accounts(), p.LastError())
	}
	// The administrator removes the file.
	if changed, err := p.Refresh(); !changed || err != nil || p.AllowsSessionAdmin(testSIDA) || p.LastError() != "" {
		t.Fatalf("removed file: changed %t, %v, accounts %v", changed, err, p.Accounts())
	}
}
