package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"github.com/xpzouying/xiaohongshu-mcp/configs"
)

func TestRunWithPanicSafeCleanupContainsCleanupPanic(t *testing.T) {
	cleanupCalls := 0
	workCalls := 0

	runWithPanicSafeCleanup(func() {
		cleanupCalls++
		panic("cleanup failed")
	}, func() {
		workCalls++
	})

	if workCalls != 1 {
		t.Fatalf("work calls = %d, want 1", workCalls)
	}
	if cleanupCalls != 1 {
		t.Fatalf("cleanup calls = %d, want 1", cleanupCalls)
	}
}

func TestRunWithPanicSafeCleanupCleansAfterWorkPanic(t *testing.T) {
	cleanupCalls := 0

	runWithPanicSafeCleanup(func() {
		cleanupCalls++
	}, func() {
		panic("wait failed")
	})

	if cleanupCalls != 1 {
		t.Fatalf("cleanup calls = %d, want 1", cleanupCalls)
	}
}

func TestSearchCanceledDuringBrowserStartupReapsOwnedProcessBeforeHandoff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("COOKIES_PATH", filepath.Join(dir, "missing.json"))
	t.Setenv("XHS_PROXY", "http://127.0.0.1:32123")
	t.Setenv("XHS_FIXTURE_START", filepath.Join(dir, "started"))
	t.Setenv("XHS_FIXTURE_ARM", filepath.Join(dir, "armed"))
	bin := filepath.Join(dir, "fixture-browser")
	require.NoError(t, os.WriteFile(bin, []byte(`#!/bin/sh
printf '%s
' "$@" > "$XHS_FIXTURE_START"
: > "$XHS_FIXTURE_ARM"
exec /bin/sleep 600
`), 0700))
	old := configs.GetBinPath()
	configs.SetBinPath(bin)
	t.Cleanup(func() { configs.SetBinPath(old) })

	gate, clock := newTestGate(t, DefaultReadLimits(), 20*time.Second)
	app := NewAppServer(&XiaohongshuService{reads: gate})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: http.Header{}}}
	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		result, _, _ := app.callSearchFeeds(ctx, req, SearchFeedsArgs{Keyword: "startup-fixture"})
		done <- result
	}()
	waitFor(t, "owned browser started", func() bool {
		_, err := os.Stat(filepath.Join(dir, "armed"))
		return err == nil
	})
	args, err := os.ReadFile(filepath.Join(dir, "started"))
	require.NoError(t, err)
	for _, want := range []string{"--headless", "--no-sandbox", "Chrome/124.0.0.0", "--proxy-server=http://127.0.0.1:32123"} {
		require.Contains(t, string(args), want)
	}
	var profile string
	for _, arg := range strings.Split(string(args), "\n") {
		if path, ok := strings.CutPrefix(arg, "--user-data-dir="); ok {
			profile = path
		}
	}
	require.DirExists(t, profile)
	cancel()
	select {
	case response := <-done:
		require.True(t, response.IsError)
		require.Contains(t, response.Content[0].(*mcp.TextContent).Text, "启动浏览器")
	case <-time.After(5 * time.Second):
		t.Fatal("search callback did not return")
	}
	waitFor(t, "search released after startup cancellation", func() bool {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return !gate.busy
	})
	require.NoDirExists(t, profile)

	mustBegin(t, gate)()
	require.Equal(t, []time.Duration{20 * time.Second}, clock.Sleeps())
	gate.mu.Lock()
	defer gate.mu.Unlock()
	require.Len(t, gate.slots, 2)
	require.Zero(t, gate.waiting)
}
