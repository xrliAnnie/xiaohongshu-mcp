package main

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestSearchAlreadyExpiredOrDisconnectedNeverTakesReadSlot(t *testing.T) {
	app := NewAppServer(NewXiaohongshuService())
	req := &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: http.Header{"X-Xhs-Post": {"9"}}}}

	for _, scenario := range []struct {
		name  string
		setup func()
		want  string
	}{
		{"missing POST", func() {}, "搜索已取消"},
		{"expired at dispatch", func() {
			app.posts.Store("9", searchPOSTLifetime{context.Background(), time.Now().Add(-111 * time.Second)})
			t.Cleanup(func() { app.posts.Delete("9") })
		}, "搜索超时：等工具调度"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			scenario.setup()
			result, _, err := app.callSearchFeeds(context.Background(), req, SearchFeedsArgs{Keyword: "fixture"})
			require.NoError(t, err)
			require.True(t, result.IsError)
			require.Contains(t, result.Content[0].(*mcp.TextContent).Text, scenario.want)
			require.Contains(t, result.Content[0].(*mcp.TextContent).Text, "本次未打开页面")
			gate := app.xiaohongshuService.reads
			gate.mu.Lock()
			defer gate.mu.Unlock()
			require.Empty(t, gate.slots)
			require.False(t, gate.busy)
		})
	}
}

func TestSearchDirectCallerAndExistingPause(t *testing.T) {
	app := NewAppServer(NewXiaohongshuService())
	result, _, err := app.callSearchFeeds(context.Background(), nil, SearchFeedsArgs{})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, result.Content[0].(*mcp.TextContent).Text, "缺少关键词")

	limit := app.xiaohongshuService.reads.Limited(429)
	result, _, err = app.callSearchFeeds(context.Background(), nil, SearchFeedsArgs{Keyword: "fixture"})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, result.Content[0].(*mcp.TextContent).Text, limit.Error())
}
