package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sirupsen/logrus"
)

// 这些测试跑真实路由和真实 MCP Server（FLY-6413）。任何用例都不能碰到账号：
// cookie 路径指向空的临时目录；可能执行 handler 的请求，只在路由表 / 工具清单核对通过后才发。
// 对带全部工具的 server 只发 tools/list，从不调用写工具。

const initializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"fly6413","version":"1"}}}`

const initializedBody = `{"jsonrpc":"2.0","method":"notifications/initialized"}`

const listToolsBody = `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`

// 测试用的假凭据，不是任何真实值。
const (
	testWriteToken  = "fly6413-test-write-token"
	wrongWriteToken = "fly6413-not-the-write-token"
)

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

func newLocalAccessServerWithToken(t *testing.T, writeToken string) (*gin.Engine, *httptest.Server) {
	t.Helper()
	// cookies.GetCookiesFilePath 依次看 $TMPDIR/cookies.json、COOKIES_PATH、./cookies.json，
	// 开发目录里的 ./cookies.json 可能是真实登录文件。
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("COOKIES_PATH", filepath.Join(dir, "cookies.json"))

	appServer := NewAppServer(NewXiaohongshuService())
	appServer.writeToken = writeToken
	router := setupRoutes(appServer)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return router, server
}

// 默认配好写凭据：不带凭据的用例因此同时证明「配了凭据，匿名请求仍然只读」。
func newLocalAccessServer(t *testing.T) (*gin.Engine, string) {
	t.Helper()
	router, server := newLocalAccessServerWithToken(t, testWriteToken)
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

type withAuthorization string

func (a withAuthorization) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	if a != "" {
		req.Header.Set("Authorization", string(a))
	}
	return http.DefaultTransport.RoundTrip(req)
}

// connect 用 go-sdk client 连接（和所有保留的本机调用方一样不带 Origin），并核对工具清单。
// 清单不符时直接 Fatal，调用方后面的请求一个都不会发。
func connect(t *testing.T, ctx context.Context, base, authorization string, want []string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "fly6413", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   base + "/mcp",
		HTTPClient: &http.Client{Transport: withAuthorization(authorization)},
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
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
		t.Fatalf("tools = %v (next cursor %q), want %v", names, listed.NextCursor, want)
	}
	return session
}

// 只能用于已经核对过「清单里没有写工具」的会话。
func assertWriteToolsUnknown(t *testing.T, ctx context.Context, session *mcp.ClientSession) {
	t.Helper()
	for _, name := range writeToolNames {
		_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: map[string]any{}})
		if err == nil || !strings.Contains(err.Error(), "unknown tool") {
			t.Errorf("call %s: error = %v, want unknown tool", name, err)
		}
	}
}

func TestLocalAccessRejectsForeignPreflight(t *testing.T) {
	_, base := newLocalAccessServer(t)

	resp := send(t, http.MethodOptions, base+"/mcp", "", http.Header{
		"Origin":                         {"https://evil.example"},
		"Access-Control-Request-Method":  {"POST"},
		"Access-Control-Request-Headers": {"content-type, authorization"},
	})

	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want 403", resp.StatusCode)
	}
	assertNoCORSHeaders(t, resp)
}

func TestLocalAccessRejectsRequestsWithOrigin(t *testing.T) {
	_, base := newLocalAccessServer(t)

	cases := []struct{ name, origin, contentType, authorization string }{
		{"foreign page", "https://evil.example", "application/json", ""},
		{"dns rebinding shape", "http://evil.example:18060", "application/json", ""},
		{"opaque origin", "null", "application/json", ""},
		{"empty origin value", "", "application/json", ""},
		{"no-cors simple request", "https://evil.example", "text/plain", ""},
		{"foreign page with the write token", "https://evil.example", "application/json", "Bearer " + testWriteToken},
		{"empty origin with the write token", "", "application/json", "Bearer " + testWriteToken},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{
				"Origin":       {tc.origin},
				"Content-Type": {tc.contentType},
				"Accept":       {"application/json, text/event-stream"},
			}
			if tc.authorization != "" {
				header.Set("Authorization", tc.authorization)
			}
			resp := send(t, http.MethodPost, base+"/mcp", initializeBody, header)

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
	t.Cleanup(cancel)

	session := connect(t, ctx, base, "", readToolNames)
	assertWriteToolsUnknown(t, ctx, session)
}

func TestLocalAccessWriteTokenSelectsTools(t *testing.T) {
	cases := []struct {
		name, configured, authorization string
		full                            bool
	}{
		{"the write token", testWriteToken, "Bearer " + testWriteToken, true},
		{"a wrong token", testWriteToken, "Bearer " + wrongWriteToken, false},
		{"the token with a suffix", testWriteToken, "Bearer " + testWriteToken + "x", false},
		{"a prefix of the token", testWriteToken, "Bearer " + testWriteToken[:len(testWriteToken)-1], false},
		{"the token without the scheme", testWriteToken, testWriteToken, false},
		{"another scheme", testWriteToken, "Basic " + testWriteToken, false},
		{"an empty bearer value", testWriteToken, "Bearer ", false},
		{"no token configured, token presented", "", "Bearer " + testWriteToken, false},
		{"no token configured, empty bearer value", "", "Bearer ", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, server := newLocalAccessServerWithToken(t, tc.configured)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			t.Cleanup(cancel)

			if tc.full {
				connect(t, ctx, server.URL, tc.authorization, allToolNames())
				return
			}
			session := connect(t, ctx, server.URL, tc.authorization, readToolNames)
			assertWriteToolsUnknown(t, ctx, session)
		})
	}
}

// HTTP/1.1 会去掉 header 末尾空格，上面的空值用例走不到这里，所以直接构造请求。
func TestLocalAccessUnconfiguredTokenMatchesNothing(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer ")

	if carriesWriteToken(req, "") {
		t.Error("an empty bearer value matched an unconfigured token")
	}
}

// openSession 用裸 HTTP 建一个会话，返回 Mcp-Session-Id。
func openSession(t *testing.T, base, authorization string) string {
	t.Helper()
	resp := send(t, http.MethodPost, base+"/mcp", initializeBody, mcpHeader("", authorization))
	id := resp.Header.Get("Mcp-Session-Id")
	if resp.StatusCode != http.StatusOK || id == "" {
		t.Fatalf("initialize: status = %d, session id present = %v", resp.StatusCode, id != "")
	}
	if resp := send(t, http.MethodPost, base+"/mcp", initializedBody, mcpHeader(id, authorization)); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("initialized: status = %d", resp.StatusCode)
	}
	return id
}

func mcpHeader(sessionID, authorization string) http.Header {
	header := http.Header{
		"Content-Type": {"application/json"},
		"Accept":       {"application/json, text/event-stream"},
	}
	if sessionID != "" {
		header.Set("Mcp-Session-Id", sessionID)
	}
	if authorization != "" {
		header.Set("Authorization", authorization)
	}
	return header
}

func listedToolCount(t *testing.T, resp *http.Response) int {
	t.Helper()
	var reply struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	return len(reply.Result.Tools)
}

// go-sdk 只在新建会话时调用 getServer，所以凭据必须对每个请求生效：
// 带凭据建的会话，离开凭据就不能用；匿名会话事后带上凭据也不会升级。
func TestLocalAccessSessionIsBoundToItsAccess(t *testing.T) {
	_, base := newLocalAccessServer(t)
	valid := "Bearer " + testWriteToken
	full := openSession(t, base, valid)
	readOnly := openSession(t, base, "")

	for _, tc := range []struct{ name, method, session, authorization string }{
		{"full session without a token", http.MethodPost, full, ""},
		{"full session with a wrong token", http.MethodPost, full, "Bearer " + wrongWriteToken},
		{"stream of the full session without a token", http.MethodGet, full, ""},
		{"delete of the full session without a token", http.MethodDelete, full, ""},
		{"read-only session presenting the token", http.MethodPost, readOnly, valid},
	} {
		resp := send(t, tc.method, base+"/mcp", listToolsBody, mcpHeader(tc.session, tc.authorization))
		if resp.StatusCode != http.StatusNotFound {
			// Fatal：隔离一旦失效，后面的断言没有意义。
			t.Fatalf("%s: status = %d, want 404", tc.name, resp.StatusCode)
		}
	}

	withOrigin := mcpHeader(full, valid)
	withOrigin.Set("Origin", "https://evil.example")
	if resp := send(t, http.MethodPost, base+"/mcp", listToolsBody, withOrigin); resp.StatusCode != http.StatusForbidden {
		t.Errorf("full session with token and foreign origin: status = %d, want 403", resp.StatusCode)
	}

	// 两个会话同时存在，各自照常；上面匿名的 DELETE 没有删掉带凭据的会话。
	resp := send(t, http.MethodPost, base+"/mcp", listToolsBody, mcpHeader(full, valid))
	if count := listedToolCount(t, resp); count != len(allToolNames()) {
		t.Errorf("full session: %d tools, want %d", count, len(allToolNames()))
	}
	resp = send(t, http.MethodPost, base+"/mcp/", listToolsBody, mcpHeader(readOnly, ""))
	if count := listedToolCount(t, resp); count != len(readToolNames) {
		t.Errorf("read-only session on /mcp/: %d tools, want %d", count, len(readToolNames))
	}

	if resp := send(t, http.MethodDelete, base+"/mcp", "", mcpHeader(full, valid)); resp.StatusCode != http.StatusNoContent {
		t.Errorf("delete with token: status = %d, want 204", resp.StatusCode)
	}
	if resp := send(t, http.MethodPost, base+"/mcp", listToolsBody, mcpHeader(full, valid)); resp.StatusCode != http.StatusNotFound {
		t.Errorf("deleted session: status = %d, want 404", resp.StatusCode)
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestLocalAccessNeverLogsTokens(t *testing.T) {
	logs := &lockedBuffer{}
	prevOut, prevErr, prevLogrus := gin.DefaultWriter, gin.DefaultErrorWriter, logrus.StandardLogger().Out
	gin.DefaultWriter, gin.DefaultErrorWriter = logs, logs
	logrus.SetOutput(logs)
	t.Cleanup(func() {
		gin.DefaultWriter, gin.DefaultErrorWriter = prevOut, prevErr
		logrus.SetOutput(prevLogrus)
	})

	_, server := newLocalAccessServerWithToken(t, testWriteToken)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	full := connect(t, ctx, server.URL, "Bearer "+testWriteToken, allToolNames())
	readOnly := connect(t, ctx, server.URL, "Bearer "+wrongWriteToken, readToolNames)
	_ = full.Close()
	_ = readOnly.Close()
	server.Close() // 等所有请求结束，日志写完

	got := logs.String()
	if !strings.Contains(got, "/mcp") {
		t.Fatalf("log capture saw no request log: %q", got)
	}
	for _, secret := range []string{testWriteToken, wrongWriteToken} {
		if strings.Contains(got, secret) {
			t.Errorf("a token appears in the logs")
		}
	}
}

func TestLocalAccessLoadWriteToken(t *testing.T) {
	file := func(content string) string {
		path := filepath.Join(t.TempDir(), "write-token")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	if token, err := loadWriteToken(""); token != "" || err != nil {
		t.Errorf("no path: token set = %v, err = %v; want read-only without error", token != "", err)
	}
	if token, err := loadWriteToken(filepath.Join(t.TempDir(), "absent")); token != "" || err != nil {
		t.Errorf("no token file: token set = %v, err = %v; want read-only without error", token != "", err)
	}
	if token, err := loadWriteToken(file(testWriteToken + "\n")); token != testWriteToken || err != nil {
		t.Errorf("file with newline: matches = %v, err = %v", token == testWriteToken, err)
	}
	for name, path := range map[string]string{
		"unreadable path": t.TempDir(), // 目录：存在但读不出内容
		"blank file":      file(" \n"),
	} {
		if token, err := loadWriteToken(path); token != "" || err == nil {
			t.Errorf("%s: token set = %v, err = %v; want an error and no token", name, token != "", err)
		}
	}
}

// 只核对路径本身，不读取：默认位置上可能是真实凭据。
func TestLocalAccessDefaultWriteTokenFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	want := filepath.Join(home, ".config", "xiaohongshu-mcp", "write-token")
	if got := defaultWriteTokenFile(); got != want {
		t.Errorf("default write token file = %q, want %q", got, want)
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
		for _, authorization := range []string{"", "Bearer " + testWriteToken} {
			header := http.Header{}
			if authorization != "" {
				header.Set("Authorization", authorization)
			}
			resp := send(t, request.method, base+request.path, "", header)
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s %s (token %v): status = %d, want 404", request.method, request.path, authorization != "", resp.StatusCode)
			}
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
