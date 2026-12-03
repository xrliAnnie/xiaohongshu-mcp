package main

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"
)

// rejectBrowserOrigin 拒绝所有带 Origin header 的请求（FLY-6413）。
// 浏览器的每个 POST（含 no-cors 和 DNS rebinding 页面）以及 CORS 模式的跨站请求都带 Origin；
// 本机客户端（Claude Code、Node / Python MCP client）不带。本服务没有认证，来自网页的请求一律不处理。
// 按「header 是否存在」判断，空值的 Origin 同样拒绝。
func rejectBrowserOrigin() gin.HandlerFunc {
	return func(c *gin.Context) {
		if len(c.Request.Header.Values("Origin")) > 0 {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		c.Next()
	}
}

// errorHandlingMiddleware 错误处理中间件
func errorHandlingMiddleware() gin.HandlerFunc {
	return gin.CustomRecovery(func(c *gin.Context, recovered any) {
		logrus.Errorf("服务器内部错误: %v, path: %s", recovered, c.Request.URL.Path)

		respondError(c, http.StatusInternalServerError, "INTERNAL_ERROR",
			"服务器内部错误", recovered)
	})
}
