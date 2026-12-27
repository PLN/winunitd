package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/PLN/winunitd/internal/protocol"
)

func TestRunRejectsIncompleteLevelFlags(t *testing.T) {
	const sid = "S-1-5-21-1-2-3-1001"
	for name, args := range map[string][]string{
		"unknown level":         {"--user-manager", sid, "--level", "admin"},
		"unknown logon":         {"--user-manager", sid, "--level", "background", "--logon", "password"},
		"bad logon session":     {"--user-manager", sid, "--level", "background", "--logon-session", "-1"},
		"instance without one":  {"--user-manager", sid, "--instance", "a"},
		"level without account": {"--level", "background"},
	} {
		t.Run(name, func(t *testing.T) {
			var out, errb bytes.Buffer
			if code := run(args, &out, &errb); code != 2 {
				t.Fatalf("exit %d stderr=%s", code, errb.String())
			}
		})
	}
}

// The name can be taken, or be lost again, for as long as the manager runs. It
// keeps trying, says each problem once, and only the manager's end ends it.
func TestOldNameIsTriedUntilTheManagerEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		var tries []time.Duration
		var reports []string
		serving := 0
		old := oldName{
			mayTake: func() bool { return time.Since(start) >= 2*oldNameRetry },
			listen: func() (net.Listener, error) {
				tries = append(tries, time.Since(start))
				if len(tries) <= 2 {
					return nil, errors.New("already taken")
				}
				return nil, nil
			},
			serve: func(ctx context.Context, _ net.Listener) error {
				if serving++; serving == 1 {
					return errors.New("accept failed")
				}
				<-ctx.Done()
				return ctx.Err()
			},
			report: func(reason string) { reports = append(reports, reason) },
			tried:  make(chan struct{}),
		}
		ended := make(chan error, 1)
		go func() { ended <- old.run(ctx) }()
		// Boot waits for this one.
		<-old.tried
		if waited := time.Since(start); waited != 0 {
			t.Errorf("first try reported after %v", waited)
		}
		time.Sleep(20 * oldNameRetry)
		synctest.Wait()
		select {
		case err := <-ended:
			t.Fatalf("ended by itself: %v", err)
		default:
		}
		cancel()
		if err := <-ended; !errors.Is(err, context.Canceled) {
			t.Fatalf("end = %v", err)
		}
		if want := []time.Duration{2 * oldNameRetry, 3 * oldNameRetry, 4 * oldNameRetry, 5 * oldNameRetry}; !slices.Equal(tries, want) {
			t.Errorf("tries at %v, want %v", tries, want)
		}
		if len(reports) != 2 || !strings.Contains(reports[0], "already taken") || !strings.Contains(reports[1], "accept failed") {
			t.Errorf("reports = %q", reports)
		}
	})
}

// A session manager leaves the old name alone unless the service says that the
// account has no background manager; session-admin never takes it.
func TestWhoMayTakeTheOldName(t *testing.T) {
	const sid = "S-1-5-21-1-2-3-1001"
	for name, tc := range map[string]struct {
		file string
		want bool
	}{
		"not allowed":     {`{"sid":"` + sid + `","levels":{"background":{"state":"not-allowed","code":"no-grant"},"session":{"state":"running"},"session-admin":{"state":"not-allowed"}}}`, true},
		"restarting":      {`{"sid":"` + sid + `","levels":{"background":{"state":"waiting"},"session":{"state":"running"},"session-admin":{"state":"not-allowed"}}}`, false},
		"not mentioned":   {`{"sid":"` + sid + `","levels":{"session":{"state":"running"}}}`, false},
		"another account": {`{"sid":"S-1-5-21-1-2-3-1002","levels":{"background":{"state":"not-allowed"},"session":{"state":"running"},"session-admin":{"state":"not-allowed"}}}`, false},
		"unusable":        {`{`, false},
		"missing":         {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if tc.file != "" {
				writeAccountLevels(t, root, sid, tc.file)
			}
			if got := mayTakeOldName(protocol.LevelSession, root, sid)(); got != tc.want {
				t.Errorf("session may take the old name = %t, want %t", got, tc.want)
			}
			if !mayTakeOldName(protocol.LevelBackground, root, sid)() {
				t.Error("background may not take the old name")
			}
			if mayTakeOldName(protocol.LevelSessionAdmin, root, sid) != nil {
				t.Error("session-admin may take the old name")
			}
		})
	}
}

func writeAccountLevels(t *testing.T, dataRoot, sid, content string) {
	t.Helper()
	dir := filepath.Join(dataRoot, "levels")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, sid+".json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
