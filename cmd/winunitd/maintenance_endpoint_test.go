package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/PLN/winunitd/internal/journal"
	"github.com/PLN/winunitd/internal/manager"
	"github.com/PLN/winunitd/internal/protocol"
	"github.com/PLN/winunitd/internal/runtime"
)

func TestControlListenerFailureClosesBothEndpoints(t *testing.T) {
	for _, failed := range []string{"control", "maintenance"} {
		t.Run(failed, func(t *testing.T) {
			control, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer control.Close()
			maintenance, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer maintenance.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ready := make(chan struct{})
			done := make(chan serveResult, 1)
			h := protocol.HandlerFunc(func(context.Context, string, json.RawMessage) (any, error) { return nil, nil })
			go func() {
				done <- serveControlEndpoints(ctx, control, maintenance, h, protocol.AllowAdmin, func() { close(ready) })
			}()
			select {
			case <-ready:
			case <-time.After(3 * time.Second):
				t.Fatal("endpoints not ready")
			}
			if failed == "control" {
				_ = control.Close()
			} else {
				_ = maintenance.Close()
			}
			select {
			case result := <-done:
				if result.err == nil {
					t.Fatal("listener failure was hidden")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("sibling listener did not stop")
			}
			for _, lis := range []net.Listener{control, maintenance} {
				conn, err := net.DialTimeout("tcp", lis.Addr().String(), time.Second)
				if err == nil {
					conn.Close()
					t.Fatal("listener remained available after sibling failure")
				}
			}
		})
	}
}

// Endpoints whose listener does not close share one limit, and the failure that
// ended serving is kept. Without one the service still ends as stopped, because
// SCM starts a failed service again, and only the record tells.
func TestStuckEndpointsShareOneLimit(t *testing.T) {
	limit := endpointCloseLimit
	endpointCloseLimit = 100 * time.Millisecond
	t.Cleanup(func() { endpointCloseLimit = limit })
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprintf("failed=%v", failed), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			broken := errors.New("injected accept failure")
			done := make(chan serveResult, 1)
			go func() {
				stuck := func(ctx context.Context) error { <-ctx.Done(); select {} }
				first := stuck
				if failed {
					first = func(context.Context) error { return broken }
				}
				done <- serveEndpoints(ctx, nil, first, stuck)
			}()
			requested := time.Now()
			if !failed {
				cancel()
			}
			select {
			case result := <-done:
				if errors.Is(result.err, broken) != failed || runtime.IsCancellation(result.err) == failed {
					t.Fatalf("service result: %v", result.err)
				}
				base := t.TempDir()
				if err := finish(base, result, nil, nil, nil, io.Discard); err != nil {
					t.Fatalf("cleanup: %v", err)
				}
				log, err := os.ReadFile(journal.DaemonLogPath(base))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(log), errEndpointsOpen.Error()) || strings.Contains(string(log), broken.Error()) != failed {
					t.Fatalf("records:\n%s", log)
				}
				if took := result.stopped.Sub(requested); took > endpointCloseLimit {
					t.Fatalf("the stop counts from %v after the request", took)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("waited for a stuck listener")
			}
		})
	}
}

func TestMaintenanceSurvivesOrdinaryConnectionSaturation(t *testing.T) {
	control, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	maintenance, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer maintenance.Close()
	m, err := manager.New(manager.Config{BaseDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	accepted := make(chan struct{}, 128)
	auth := func(conn net.Conn) (protocol.Peer, error) {
		if conn.LocalAddr().String() == control.Addr().String() {
			accepted <- struct{}{}
		}
		return protocol.Peer{Administrator: true}, nil
	}
	ready := make(chan struct{})
	done := make(chan serveResult, 1)
	go func() {
		done <- serveControlEndpoints(ctx, control, maintenance, &manager.Control{Units: m}, auth, func() { close(ready) })
	}()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("endpoints did not become ready")
	}
	for i := 0; i < 128; i++ {
		conn, err := net.Dial("tcp", control.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		select {
		case <-accepted:
		case <-ctx.Done():
			t.Fatal("normal connections did not reach saturation")
		}
	}
	// The ordinary transport is full before any request bytes are sent.
	conn, err := net.Dial("tcp", maintenance.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	result, err := protocol.NewClient(conn).Maintenance(ctx, protocol.MaintenanceParams{TimeoutMS: 1000})
	if err != nil || result.State != "quiesced" {
		t.Fatalf("maintenance starved behind raw control connections: %+v %v", result, err)
	}
	if _, err := m.Reload(); err == nil {
		t.Fatal("maintenance did not close normal work admission")
	}
}
