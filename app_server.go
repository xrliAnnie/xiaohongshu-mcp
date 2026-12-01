package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sirupsen/logrus"
)

// AppServer 应用服务器结构体，封装所有服务和处理器
type AppServer struct {
	xiaohongshuService *XiaohongshuService
	writes             writeService // 真正执行写操作的一层
	gate               *writeGate   // 写窗口和逐条批准
	mcpServer          *mcp.Server  // 读入口 /mcp
	writeMCPServer     *mcp.Server  // 写入口 /write/mcp
	router             *gin.Engine
	httpServer         *http.Server
}

// writeService 是写操作里真正操作账号的那一步。
type writeService interface {
	PublishContent(ctx context.Context, req *PublishRequest) (*PublishResponse, error)
	PublishVideo(ctx context.Context, req *PublishVideoRequest) (*PublishVideoResponse, error)
	PostCommentToFeed(ctx context.Context, feedID, xsecToken, content string) (*PostCommentResponse, error)
	ReplyCommentToFeed(ctx context.Context, feedID, xsecToken, commentID, userID, content string) (*ReplyCommentResponse, error)
	LikeFeed(ctx context.Context, feedID, xsecToken string) (*ActionResult, error)
	UnlikeFeed(ctx context.Context, feedID, xsecToken string) (*ActionResult, error)
	FavoriteFeed(ctx context.Context, feedID, xsecToken string) (*ActionResult, error)
	UnfavoriteFeed(ctx context.Context, feedID, xsecToken string) (*ActionResult, error)
	DeleteCookies(ctx context.Context) error
}

// NewAppServer 创建新的应用服务器实例。默认没配 Duo：写一律被拒；main 按启动参数换掉 gate。
func NewAppServer(xiaohongshuService *XiaohongshuService) *AppServer {
	appServer := &AppServer{
		xiaohongshuService: xiaohongshuService,
		writes:             xiaohongshuService,
		gate:               newWriteGate(gateConfig{DefaultMinutes: defaultWindowMinutes, Media: newMediaStore("", "")}),
	}

	// 初始化 MCP Server（需要在创建 appServer 之后，因为工具注册需要访问 appServer）
	appServer.mcpServer, appServer.writeMCPServer = InitMCPServer(appServer)

	return appServer
}

// Start 启动服务器
func (s *AppServer) Start(port string) error {
	s.router = setupRoutes(s)

	s.httpServer = &http.Server{
		Addr:    port,
		Handler: s.router,
	}

	// 启动服务器的 goroutine
	go func() {
		logrus.Infof("启动 HTTP 服务器: %s", port)
		if err := s.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logrus.Errorf("服务器启动失败: %v", err)
			os.Exit(1)
		}
	}()

	// 等待中断信号
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	logrus.Infof("正在关闭服务器...")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := s.httpServer.Shutdown(ctx); err != nil {
		logrus.Warnf("等待连接关闭超时，强制退出: %v", err)
	} else {
		logrus.Infof("服务器已优雅关闭")
	}

	return nil
}
