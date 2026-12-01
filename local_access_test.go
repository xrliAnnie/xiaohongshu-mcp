package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// 这些测试跑真实路由和真实 MCP Server（FLY-6413、FLY-6437）。任何用例都不能碰到账号：
// HOME / cookie 路径指向空的临时目录；写入口只核对工具清单和窗口外的拒绝。

const initializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"fly6437","version":"1"}}}`

const initializedBody = `{"jsonrpc":"2.0","method":"notifications/initialized"}`

const listToolsBody = `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`

var readToolNames = []string{
	"check_login_status", "get_collection_content", "get_feed_detail",
	"get_login_qrcode", "list_collections", "list_feeds", "list_saved_content",
	"search_feeds", "user_profile",
}

var writeToolNames = []string{
	"delete_cookies", "favorite_feed", "like_feed", "post_comment_to_feed",
	"publish_content", "publish_with_video", "reply_comment_in_feed",
}

func allToolNames() []string {
	names := append(slices.Clone(readToolNames), writeToolNames...)
	slices.Sort(names)
	return names
}

// 默认装配：没有 Duo、没有 webhook，写全部被拒。
func newLocalAccessServer(t *testing.T) (*gin.Engine, string) {
	t.Helper()
	isolateEnv(t)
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

// connect 用 go-sdk client 连接（和所有本机调用方一样不带 Origin），并核对工具清单。
// 清单不符时直接 Fatal，调用方后面的请求一个都不会发。
func connect(t *testing.T, ctx context.Context, endpoint string, want []string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "fly6437", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint}, nil)
	if err != nil {
		t.Fatalf("connect %s: %v", endpoint, err)
	}
	t.Cleanup(func() { _ = session.Close() })

	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	names := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, want) || listed.NextCursor != "" {
		t.Fatalf("%s: tools = %v (next cursor %q), want %v", endpoint, names, listed.NextCursor, want)
	}
	return session
}

// openSession 用裸 HTTP 建一个会话，返回 Mcp-Session-Id。
func openSession(t *testing.T, endpoint string) string {
	t.Helper()
	resp := send(t, http.MethodPost, endpoint, initializeBody, mcpHeader(""))
	id := resp.Header.Get("Mcp-Session-Id")
	if resp.StatusCode != http.StatusOK || id == "" {
		t.Fatalf("initialize %s: status = %d, session id present = %v", endpoint, resp.StatusCode, id != "")
	}
	if resp := send(t, http.MethodPost, endpoint, initializedBody, mcpHeader(id)); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("initialized: status = %d", resp.StatusCode)
	}
	return id
}

func mcpHeader(sessionID string) http.Header {
	header := http.Header{
		"Content-Type": {"application/json"},
		"Accept":       {"application/json, text/event-stream"},
	}
	if sessionID != "" {
		header.Set("Mcp-Session-Id", sessionID)
	}
	return header
}

func rawToolsList(t *testing.T, endpoint, sessionID string) json.RawMessage {
	t.Helper()
	resp := send(t, http.MethodPost, endpoint, listToolsBody, mcpHeader(sessionID))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools/list %s: status = %d", endpoint, resp.StatusCode)
	}
	var reply struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	return reply.Result
}

func TestLocalAccessRejectsForeignPreflight(t *testing.T) {
	_, base := newLocalAccessServer(t)

	for _, path := range []string{"/mcp", "/write/mcp", "/write-window/open"} {
		resp := send(t, http.MethodOptions, base+path, "", http.Header{
			"Origin":                         {"https://evil.example"},
			"Access-Control-Request-Method":  {"POST"},
			"Access-Control-Request-Headers": {"content-type"},
		})
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: status = %d, want 403", path, resp.StatusCode)
		}
		assertNoCORSHeaders(t, resp)
	}
}

// T13：任何带 Origin 的请求（浏览器网页）一律 403。
func TestLocalAccessRejectsRequestsWithOrigin(t *testing.T) {
	_, base := newLocalAccessServer(t)

	requests := []struct{ method, path, body string }{
		{http.MethodPost, "/mcp", initializeBody},
		{http.MethodPost, "/write/mcp", initializeBody},
		{http.MethodGet, "/write-window", ""},
		{http.MethodPost, "/write-window/open", `{}`},
		{http.MethodPost, "/write-window/close", `{}`},
	}
	origins := []struct{ name, origin, contentType string }{
		{"foreign page", "https://evil.example", "application/json"},
		{"dns rebinding shape", "http://evil.example:18060", "application/json"},
		{"opaque origin", "null", "application/json"},
		{"empty origin value", "", "application/json"},
		{"no-cors simple request", "https://evil.example", "text/plain"},
	}
	for _, request := range requests {
		for _, tc := range origins {
			t.Run(request.method+" "+request.path+" "+tc.name, func(t *testing.T) {
				resp := send(t, request.method, base+request.path, request.body, http.Header{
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
}

// T12：读入口的 tools/list 与 FLY-6436 上线版逐字节相同（flywheel 钉值 a774d43e…）。
// testdata 里的 golden 是在本单改动前的 FLY-6436 提交上抓的。
func TestLocalAccessReadEntryToolsListIsUnchanged(t *testing.T) {
	want, err := os.ReadFile("testdata/read_tools_list.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	_, base := newLocalAccessServer(t)

	got := rawToolsList(t, base+"/mcp", openSession(t, base+"/mcp"))
	if !bytes.Equal(got, want) {
		t.Errorf("read tools/list changed:\n got %s\nwant %s", got, want)
	}
}

func TestLocalAccessPathSelectsTools(t *testing.T) {
	_, base := newLocalAccessServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)

	reader := connect(t, ctx, base+"/mcp", readToolNames)
	for _, name := range writeToolNames {
		_, err := reader.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: map[string]any{}})
		if err == nil || !strings.Contains(err.Error(), "unknown tool") {
			t.Errorf("call %s on /mcp: error = %v, want unknown tool", name, err)
		}
	}
	connect(t, ctx, base+"/write/mcp", allToolNames())

	// 带不带 Authorization 都一样：入口只按路径分。
	resp := send(t, http.MethodPost, base+"/mcp", listToolsBody, func() http.Header {
		header := mcpHeader(openSession(t, base+"/mcp"))
		header.Set("Authorization", "Bearer anything")
		return header
	}())
	var reply struct {
		Result struct {
			Tools []struct{} `json:"tools"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil || len(reply.Result.Tools) != len(readToolNames) {
		t.Errorf("/mcp with Authorization: %d tools, err %v", len(reply.Result.Tools), err)
	}
	// "/write/mcp/" 会被 gin 重定向回同一个入口，不另算。
	for _, path := range []string{"/write/mcp/x", "/write"} {
		if resp := send(t, http.MethodPost, base+path, initializeBody, mcpHeader("")); resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusMovedPermanently && resp.StatusCode != http.StatusTemporaryRedirect {
			t.Errorf("%s: status = %d, want not served", path, resp.StatusCode)
		}
	}
}

// 两个入口各自一张会话表。
func TestLocalAccessSessionsDoNotCrossEntries(t *testing.T) {
	_, base := newLocalAccessServer(t)
	readSession := openSession(t, base+"/mcp")
	writeSession := openSession(t, base+"/write/mcp")

	for _, tc := range []struct{ method, path, session string }{
		{http.MethodPost, "/write/mcp", readSession},
		{http.MethodGet, "/write/mcp", readSession},
		{http.MethodDelete, "/write/mcp", readSession},
		{http.MethodPost, "/mcp", writeSession},
		{http.MethodPost, "/mcp/", writeSession},
	} {
		if resp := send(t, tc.method, base+tc.path, listToolsBody, mcpHeader(tc.session)); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s %s with the other entry's session: status = %d, want 404", tc.method, tc.path, resp.StatusCode)
		}
	}
	if raw := rawToolsList(t, base+"/mcp/", readSession); !bytes.Contains(raw, []byte(`"search_feeds"`)) {
		t.Errorf("read session on /mcp/: %s", raw)
	}
}

// 上游以后新加的工具：不在名单里，两个入口都看不到。
func TestLocalAccessOnlyListedToolsAreRegistered(t *testing.T) {
	isolateEnv(t)
	app := NewAppServer(NewXiaohongshuService())
	rogue := toolDefinition{name: "upstream_new_write_tool", add: func(server *mcp.Server) {
		mcp.AddTool(server, &mcp.Tool{Name: "upstream_new_write_tool", Description: "x"},
			func(context.Context, *mcp.CallToolRequest, any) (*mcp.CallToolResult, any, error) {
				return nil, nil, nil
			})
	}}
	definitions := append(toolDefinitions(app), rogue)
	for entry, allowed := range map[string][]string{"/mcp": readEntryTools, "/write/mcp": writeEntryTools()} {
		server := newMCPServerWith(definitions, allowed)
		httpServer := httptest.NewServer(newMCPHandler(server))
		t.Cleanup(httpServer.Close)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		t.Cleanup(cancel)
		want := readToolNames
		if entry == "/write/mcp" {
			want = allToolNames()
		}
		connect(t, ctx, httpServer.URL, want)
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
