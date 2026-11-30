package main

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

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
	// 读入口 /mcp 和写入口 /write/mcp 各一个 server、各一个 handler（会话表互不相通）：
	// 在一个入口建的会话拿到另一个入口是 404。写工具执行前还要过写窗口（FLY-6437）。
	readEndpoint := gin.WrapH(newMCPHandler(appServer.mcpServer))
	router.Any("/mcp", readEndpoint)
	router.Any("/mcp/*path", readEndpoint)
	router.Any("/write/mcp", gin.WrapH(newMCPHandler(appServer.writeMCPServer)))

	// 写窗口：开（要她在手机上批准）、关、查。普通 HTTP，浏览器请求同样被 Origin 规则拒掉。
	router.GET("/write-window", func(c *gin.Context) { appServer.gate.handleStatus(c) })
	router.POST("/write-window/open", func(c *gin.Context) { appServer.gate.handleOpen(c) })
	router.POST("/write-window/close", func(c *gin.Context) { appServer.gate.handleClose(c) })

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
