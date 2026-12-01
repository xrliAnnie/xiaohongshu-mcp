package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sirupsen/logrus"
	"github.com/xpzouying/xiaohongshu-mcp/browser"
	"github.com/xpzouying/xiaohongshu-mcp/configs"
)

// serviceOptions 是写功能相关的启动参数（FLY-6437）。
type serviceOptions struct {
	duoConfig      string
	writeLogConfig string
	windowMinutes  int64
	perAction      bool
	mediaInbox     string
}

func main() {
	var (
		headless        bool
		binPath         string // 浏览器二进制文件路径
		port            string
		prefetchBrowser bool
		options         serviceOptions
	)
	flag.BoolVar(&headless, "headless", true, "是否无头模式")
	flag.StringVar(&binPath, "bin", "", "浏览器二进制文件路径")
	flag.StringVar(&port, "port", ":18060", "端口")
	flag.BoolVar(&prefetchBrowser, "prefetch-browser", false, "只下载并校验一次 Chromium，打印路径后退出")
	flag.StringVar(&options.duoConfig, "duo-config", "", "Duo 配置文件；不给 = 写功能关闭")
	flag.StringVar(&options.writeLogConfig, "write-log-config", "", "发帖记录 webhook 配置文件")
	flag.Int64Var(&options.windowMinutes, "write-window-minutes", defaultWindowMinutes, "写窗口默认分钟数")
	flag.BoolVar(&options.perAction, "per-action-approval", false, "写窗口没开时，每次写单独发一条 Duo 推送")
	flag.StringVar(&options.mediaInbox, "media-inbox", "", "本地图片和视频的交接目录；不给 = 本地路径直接用")
	flag.Parse()

	if prefetchBrowser {
		path, err := browser.PrefetchChromium()
		if err != nil {
			logrus.Fatalf("failed to prefetch chromium: %v", err)
		}
		fmt.Println(path)
		return
	}
	if !validWindowMinutes(options.windowMinutes) {
		logrus.Fatalf("-write-window-minutes 要在 1 到 %d 之间", maxWindowMinutes)
	}

	if len(binPath) == 0 {
		binPath = os.Getenv("ROD_BROWSER_BIN")
	}

	configs.InitHeadless(headless)
	configs.SetBinPath(binPath)

	// 初始化服务
	xiaohongshuService := NewXiaohongshuService()

	// 创建并启动应用服务器
	appServer := NewAppServer(xiaohongshuService)
	home, err := os.UserHomeDir()
	if err != nil {
		logrus.Fatalf("找不到 home 目录: %v", err)
	}
	appServer.gate = buildWriteGate(options, home)
	if err := appServer.Start(port); err != nil {
		logrus.Fatalf("failed to run server: %v", err)
	}
}

// buildWriteGate 读两个配置文件（读不到或格式不对就关掉对应功能，读照常），
// 状态文件和媒体副本放在 home 下（部署时 plist 把 HOME 指到服务自己的数据目录）。
func buildWriteGate(options serviceOptions, home string) *writeGate {
	var duo duoClient
	if options.duoConfig != "" {
		if config, err := loadDuoConfig(options.duoConfig); err != nil {
			logrus.Errorf("Duo 配置不可用，写功能关闭: %v", err)
		} else {
			duo = newDuoAuthClient(*config, nil)
		}
	}
	var writeLog writeLogger
	if options.writeLogConfig != "" {
		if config, err := loadWriteLogConfig(options.writeLogConfig); err != nil {
			logrus.Errorf("发帖记录配置不可用: %v", err)
		} else {
			writeLog = newDiscordLogger(*config, nil)
		}
	}
	media := newMediaStore(options.mediaInbox, filepath.Join(home, "media"))
	media.removeLeftovers()
	logrus.Infof("写窗口: 默认 %d 分钟，逐条批准 %v，Duo %v，发帖记录 %v",
		options.windowMinutes, options.perAction, duo != nil, writeLog != nil)
	return newWriteGate(gateConfig{
		PerAction:      options.perAction,
		DefaultMinutes: options.windowMinutes,
		Duo:            duo,
		Log:            writeLog,
		Media:          media,
		StatePath:      filepath.Join(home, "gate-state.json"),
	})
}
