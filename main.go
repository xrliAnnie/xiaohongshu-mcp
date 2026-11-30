package main

import (
	"flag"
	"os"

	"github.com/sirupsen/logrus"
	"github.com/xpzouying/xiaohongshu-mcp/configs"
)

func main() {
	var (
		headless bool
		binPath  string // 浏览器二进制文件路径
		port     string
		// 写操作凭据文件；凭据本身不走命令行参数
		writeTokenFile string
	)
	flag.BoolVar(&headless, "headless", true, "是否无头模式")
	flag.StringVar(&binPath, "bin", "", "浏览器二进制文件路径")
	flag.StringVar(&port, "port", ":18060", "端口")
	flag.StringVar(&writeTokenFile, "write-token-file", defaultWriteTokenFile(), "写操作凭据文件（权限 0600）；文件不存在时只提供读工具")
	flag.Parse()

	if len(binPath) == 0 {
		binPath = os.Getenv("ROD_BROWSER_BIN")
	}

	configs.InitHeadless(headless)
	configs.SetBinPath(binPath)

	// 初始化服务
	xiaohongshuService := NewXiaohongshuService()

	// 读不到凭据时照常提供读工具，写操作保持关闭
	writeToken, err := loadWriteToken(writeTokenFile)
	if err != nil {
		logrus.Errorf("写操作保持关闭: %v", err)
	}

	// 创建并启动应用服务器
	appServer := NewAppServer(xiaohongshuService)
	appServer.writeToken = writeToken
	logrus.Infof("写操作凭据已配置: %v", writeToken != "")
	if err := appServer.Start(port); err != nil {
		logrus.Fatalf("failed to run server: %v", err)
	}
}
