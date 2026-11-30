package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// 这些测试跑真实路由和真实 MCP Server（FLY-6413）。任何用例都不能碰到账号：
// cookie 路径指向空的临时目录；可能执行 handler 的请求，只在路由表 / 工具清单核对通过后才发。

const initializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"fly6413","version":"1"}}}`

func newLocalAccessServer(t *testing.T) (*gin.Engine, string) {
	t.Helper()
	// cookies.GetCookiesFilePath 依次看 $TMPDIR/cookies.json、COOKIES_PATH、./cookies.json，
	// 开发目录里的 ./cookies.json 可能是真实登录文件。
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("COOKIES_PATH", filepath.Join(dir, "cookies.json"))

	router := setupRoutes(NewAppServer(NewXiaohongshuService()))
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return router, server.URL
}

func send(t *testing.T, method, url, body string, header http.Header) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range header {
		req.Header[name] = values
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	})
	return resp
}

func assertNoCORSHeaders(t *testing.T, resp *http.Response) {
	t.Helper()
	for name := range resp.Header {
		if strings.HasPrefix(name, "Access-Control-Allow-") {
			t.Errorf("response carries %s: %q", name, resp.Header.Get(name))
		}
	}
}

func TestLocalAccessRejectsForeignPreflight(t *testing.T) {
	_, base := newLocalAccessServer(t)

	resp := send(t, http.MethodOptions, base+"/mcp", "", http.Header{
		"Origin":                         {"https://evil.example"},
		"Access-Control-Request-Method":  {"POST"},
		"Access-Control-Request-Headers": {"content-type"},
	})

	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want 403", resp.StatusCode)
	}
	assertNoCORSHeaders(t, resp)
}

func TestLocalAccessRejectsRequestsWithOrigin(t *testing.T) {
	_, base := newLocalAccessServer(t)

	cases := []struct{ name, origin, contentType string }{
		{"foreign page", "https://evil.example", "application/json"},
		{"dns rebinding shape", "http://evil.example:18060", "application/json"},
		{"opaque origin", "null", "application/json"},
		{"empty origin value", "", "application/json"},
		{"no-cors simple request", "https://evil.example", "text/plain"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := send(t, http.MethodPost, base+"/mcp", initializeBody, http.Header{
				"Origin":       {tc.origin},
				"Content-Type": {tc.contentType},
				"Accept":       {"application/json, text/event-stream"},
			})

			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("status = %d, want 403", resp.StatusCode)
			}
			assertNoCORSHeaders(t, resp)
		})
	}
}

func TestLocalAccessLocalClientSeesOnlyReadTools(t *testing.T) {
	_, base := newLocalAccessServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// go-sdk client 和所有保留的本机调用方一样，不带 Origin。
	client := mcp.NewClient(&mcp.Implementation{Name: "fly6413", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: base + "/mcp"}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer session.Close()

	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	names := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	want := []string{
		"check_login_status", "get_collection_content", "get_feed_detail",
		"get_login_qrcode", "list_collections", "list_feeds", "list_saved_content",
		"search_feeds", "user_profile",
	}
	// 故意用 Fatal：只要还有写工具在清单里，下面的调用一个都不能发。
	if !slices.Equal(names, want) || listed.NextCursor != "" {
		t.Fatalf("tools = %v (next cursor %q), want %v", names, listed.NextCursor, want)
	}

	for _, name := range []string{
		"publish_content", "publish_with_video", "post_comment_to_feed",
		"reply_comment_in_feed", "like_feed", "favorite_feed", "delete_cookies",
	} {
		_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: map[string]any{}})
		if err == nil || !strings.Contains(err.Error(), "unknown tool") {
			t.Errorf("call %s: error = %v, want unknown tool", name, err)
		}
	}
}

func TestLocalAccessHasNoRESTAPI(t *testing.T) {
	router, base := newLocalAccessServer(t)

	// 故意用 Fatal：REST 路由一旦回来，下面的请求可能拉起浏览器。
	for _, route := range router.Routes() {
		if strings.HasPrefix(route.Path, "/api/v1") {
			t.Fatalf("REST route still registered: %s %s", route.Method, route.Path)
		}
	}

	for _, request := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/publish"},
		{http.MethodPost, "/api/v1/publish_video"},
		{http.MethodPost, "/api/v1/feeds/comment"},
		{http.MethodPost, "/api/v1/feeds/comment/reply"},
		{http.MethodDelete, "/api/v1/login/cookies"},
		{http.MethodGet, "/api/v1/feeds/list"},
	} {
		resp := send(t, request.method, base+request.path, "", nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s: status = %d, want 404", request.method, request.path, resp.StatusCode)
		}
	}
}

func TestLocalAccessHealthHasNoCORSHeaders(t *testing.T) {
	_, base := newLocalAccessServer(t)

	resp := send(t, http.MethodGet, base+"/health", "", nil)

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	assertNoCORSHeaders(t, resp)
}
