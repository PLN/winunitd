package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"

	"github.com/PLN/winunitd/internal/protocol"
)

// Managers up to 0.6.3 can answer with the same page and cursor forever.
func TestLogsStopsWhenTheCursorDoesNotMove(t *testing.T) {
	requests := 0
	dial := func(ctx context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			protocol.ServeConn(ctx, server, protocol.HandlerFunc(func(context.Context, string, json.RawMessage) (any, error) {
				if requests++; requests > 3 {
					return nil, protocol.ErrFailed("asked for the same page again")
				}
				return protocol.LogsResult{Unit: "work.service", Cursor: "c1", More: true, Entries: []protocol.LogEntry{{Message: "a line"}}}, nil
			}), protocol.AllowAdmin)
		}()
		return client, nil
	}
	var out, errb bytes.Buffer
	code := runCLI([]string{"logs", "work"}, &out, &errb, dial)
	if code != 1 || requests != 2 || strings.Count(out.String(), "a line") != 1 || !strings.Contains(errb.String(), `cursor "c1"`) {
		t.Fatalf("exit %d after %d requests\nstdout: %s\nstderr: %s", code, requests, out.String(), errb.String())
	}
}
