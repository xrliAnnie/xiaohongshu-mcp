package main

import (
	"context"
	"net/http"
	"strings"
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

// 崩溃离 110 秒总期限很近时，回包走 failure()：限流优先，其次崩溃，最后才是超时。
func TestSearchDeadlineResponseNamesCrashAndLimit(t *testing.T) {
	limit := &ReadLimitError{Kind: ReadLimitPaused, Status: 461}
	for _, tc := range []struct {
		name             string
		crashed, limited bool
		want             string
	}{
		{"crash", true, false, "页面渲染进程崩溃："},
		{"limit", false, true, limit.Error()},
		{"limit and crash", true, true, limit.Error()},
		{"neither", false, false, "搜索超时："},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate, _ := newTestGate(t, DefaultReadLimits(), 20*time.Second)
			mustBegin(t, gate)() // 下一次读取要等间隔，闸门会带着本次搜索的 ctx 调 sleep
			gate.sleep = func(ctx context.Context, _ time.Duration) error {
				run := ctx.Value(searchExecutionKey{}).(*searchExecution)
				run.crashed.Store(tc.crashed)
				if tc.limited {
					run.limited.Store(limit)
				}
				<-ctx.Done()
				return ctx.Err()
			}
			app := NewAppServer(&XiaohongshuService{reads: gate})
			app.posts.Store("9", searchPOSTLifetime{context.Background(), time.Now().Add(time.Second - searchResponseBudget)})
			req := &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: http.Header{"X-Xhs-Post": {"9"}}}}

			result, _, err := app.callSearchFeeds(context.Background(), req, SearchFeedsArgs{Keyword: "fixture"})
			require.NoError(t, err)
			require.True(t, result.IsError)
			text := result.Content[0].(*mcp.TextContent).Text
			require.True(t, strings.HasPrefix(text, tc.want), text)
		})
	}
}
