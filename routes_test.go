package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/xpzouying/xiaohongshu-mcp/configs"
)

func newSearchHTTPFixture(t *testing.T, gate *ReadGate, protocol string) (*httptest.Server, string, *AppServer) {
	t.Helper()
	// A failure path must remain isolated too.
	site := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(site.Close)
	t.Cleanup(configs.InitBaseURL)
	t.Setenv("XHS_BASE_URL", site.URL)
	t.Setenv("XHS_PROXY", "")
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("COOKIES_PATH", t.TempDir()+"/missing.json")
	configs.InitBaseURL()
	app := NewAppServer(&XiaohongshuService{reads: gate})
	server := httptest.NewServer(setupRoutes(app))
	t.Cleanup(server.Close)
	resp := sendSearchPOST(t, server.URL+"/mcp", "", strings.Replace(initializeBody, "2025-06-18", protocol, 1))
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	session := resp.Header.Get("Mcp-Session-Id")
	require.NotEmpty(t, session)
	resp = sendSearchPOST(t, server.URL+"/mcp", session, initializedBody)
	defer resp.Body.Close()
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodDelete, server.URL+"/mcp", nil)
		req.Header.Set("Mcp-Session-Id", session)
		resp, err := server.Client().Do(req)
		if err == nil {
			resp.Body.Close()
		}
	})
	return server, session, app
}

func searchPOST(ctx context.Context, endpoint, session, body string) *http.Request {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		panic(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Session-Id", session)
	return req
}

func sendSearchPOST(t *testing.T, endpoint, session, body string) *http.Response {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(searchPOST(context.Background(), endpoint, session, body))
	require.NoError(t, err)
	return resp
}

func searchCall(id int) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"search_feeds","arguments":{"keyword":"fixture"}}}`, id)
}

func TestSearchDisconnectCancelsOnlyItsPOST(t *testing.T) {
	gate, _ := newTestGate(t, DefaultReadLimits(), 0)
	finish := mustBegin(t, gate)
	t.Cleanup(finish)
	server, session, app := newSearchHTTPFixture(t, gate, "2025-06-18")
	start := func(id int, path string) (context.CancelFunc, <-chan error) {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() {
			req := searchPOST(ctx, server.URL+path, session, searchCall(id))
			req.Header.Set("X-Xhs-Post", "1")
			resp, err := server.Client().Do(req)
			if err == nil {
				resp.Body.Close()
			}
			done <- err
		}()
		return cancel, done
	}

	cancelFirst, first := start(2, "/mcp")
	waitFor(t, "first search queued", func() bool { return queueLen(gate) == 1 })
	_, sibling := start(3, "/mcp/other")
	waitFor(t, "second search queued", func() bool { return queueLen(gate) == 2 })

	get, _ := http.NewRequest(http.MethodGet, server.URL+"/mcp", nil)
	get.Header.Set("Accept", "text/event-stream")
	get.Header.Set("Mcp-Session-Id", session)
	stream, err := server.Client().Do(get)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, stream.StatusCode)
	require.NoError(t, stream.Body.Close())
	require.Equal(t, 2, queueLen(gate))

	cancelFirst()
	require.ErrorIs(t, <-first, context.Canceled)
	waitFor(t, "disconnected POST removed from queue", func() bool { return queueLen(gate) == 1 })
	select {
	case err := <-sibling:
		t.Fatalf("sibling POST ended early: %v", err)
	default:
	}

	resp := sendSearchPOST(t, server.URL+"/mcp", session,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":3,"reason":"fixture"}}`)
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	waitFor(t, "explicit cancellation removed sibling", func() bool { return queueLen(gate) == 0 })
	waitFor(t, "request mapping removed", func() bool {
		empty := true
		app.posts.Range(func(_, _ any) bool { empty = false; return false })
		return empty
	})
	gate.mu.Lock()
	defer gate.mu.Unlock()
	require.Len(t, gate.slots, 1)
	require.Zero(t, gate.waiting)
}

func TestBatchCancellationIsPerToolUntilPOSTDisconnect(t *testing.T) {
	gate, _ := newTestGate(t, DefaultReadLimits(), 0)
	t.Cleanup(mustBegin(t, gate))
	server, session, _ := newSearchHTTPFixture(t, gate, "2025-03-26")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		req := searchPOST(ctx, server.URL+"/mcp", session, "["+searchCall(2)+","+searchCall(3)+"]")
		req.Header.Set("Mcp-Protocol-Version", "2025-03-26")
		resp, err := server.Client().Do(req)
		if err == nil {
			resp.Body.Close()
		}
		done <- err
	}()
	waitFor(t, "both tools in batch queued", func() bool { return queueLen(gate) == 2 })
	resp := sendSearchPOST(t, server.URL+"/mcp", session,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	waitFor(t, "one tool remains queued", func() bool { return queueLen(gate) == 1 })
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("batch POST did not end")
	}
	waitFor(t, "remaining tool canceled with batch POST", func() bool { return queueLen(gate) == 0 })
}
