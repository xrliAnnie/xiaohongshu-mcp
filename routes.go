package main

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const searchPOSTHeader = "X-Xhs-Post"

type searchPOSTLifetime struct {
	ctx     context.Context
	started time.Time
}

// setupRoutes 设置路由配置
func setupRoutes(appServer *AppServer) *gin.Engine {
	// 设置 Gin 模式
	gin.SetMode(gin.ReleaseMode)

	router := gin.New()
	router.Use(gin.Logger())
	router.Use(gin.Recovery())

	// 添加中间件
	router.Use(errorHandlingMiddleware())
	router.Use(rejectBrowserOrigin())

	// 健康检查
	router.GET("/health", healthHandler)

	// MCP 端点 - 使用官方 SDK 的 Streamable HTTP Handler
	// SDK 只在新建会话时调用 getServer，之后按 Mcp-Session-Id 直接进会话。所以两个 server
	// 各用一个 handler（会话表互不相通），每个请求按自己带的凭据选 handler：
	// 带凭据建的会话离开凭据就查不到，匿名会话事后带上凭据也不会升级。
	readOnlyHandler := newMCPHandler(appServer.mcpServer)
	fullHandler := newMCPHandler(appServer.fullMCPServer)
	mcpEndpoint := gin.WrapF(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			started := time.Now()
			id := strconv.FormatUint(appServer.postSequence.Add(1), 10)
			ctx, cancel := context.WithCancel(r.Context())
			appServer.posts.Store(id, searchPOSTLifetime{ctx, started})
			defer appServer.posts.Delete(id)
			defer cancel()
			r = r.Clone(ctx)
			r.Header.Set(searchPOSTHeader, id)
		}
		if carriesWriteToken(r, appServer.writeToken) {
			fullHandler.ServeHTTP(w, r)
			return
		}
		readOnlyHandler.ServeHTTP(w, r)
	})
	router.Any("/mcp", mcpEndpoint)
	router.Any("/mcp/*path", mcpEndpoint)

	return router
}

func newMCPHandler(server *mcp.Server) http.Handler {
	return mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{
			JSONResponse: true, // 支持 JSON 响应
		},
	)
}
