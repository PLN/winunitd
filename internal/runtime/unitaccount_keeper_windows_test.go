//go:build windows

package runtime

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/windows"
)

// unwatchableKeeper is a live profile keeper that Windows cannot wait for.
type unwatchableKeeper struct {
	fakeKeeper
	exited atomic.Bool
}

func (k *unwatchableKeeper) Alive() bool { return !k.exited.Load() }

func (*unwatchableKeeper) Wait(context.Context) error { return windows.ERROR_NOT_ENOUGH_MEMORY }

// A unit's processes end with its profile keeper, and only then: failing to
// wait for the keeper is not its end.
func TestFailedKeeperWaitDoesNotEndTheUnit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keeper := &unwatchableKeeper{}
		s := &AccountSession{plat: accountPlatform{keeper: keeper, keeperEnded: make(chan struct{})}}
		killed := make(chan struct{})
		s.onKeeperExit(func() { close(killed) })
		go s.watchKeeper(keeper)
		select {
		case <-killed:
			t.Fatal("unit ended while its keeper was alive")
		case <-time.After(10 * keeperWaitRetry):
		}
		keeper.exited.Store(true)
		select {
		case <-killed:
		case <-time.After(10 * keeperWaitRetry):
			t.Fatal("unit outlived its keeper")
		}
	})
}
