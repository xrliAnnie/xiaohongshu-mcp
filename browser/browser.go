// Package browser 用管道启动并控制 Chromium（FLY-6437）：不开调试端口，不加 --no-sandbox。
package browser

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
	"github.com/go-rod/stealth"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
	"github.com/xpzouying/xiaohongshu-mcp/cookies"
)

// 与原来 headless_browser 用的 UA 相同。
const userAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"

type browserConfig struct {
	binPath string
}

type Option func(*browserConfig)

func WithBinPath(binPath string) Option {
	return func(c *browserConfig) {
		c.binPath = binPath
	}
}

// maskProxyCredentials masks username and password in proxy URL for safe logging.
func maskProxyCredentials(proxyURL string) string {
	u, err := url.Parse(proxyURL)
	if err != nil || u.User == nil {
		return proxyURL
	}
	if _, hasPassword := u.User.Password(); hasPassword {
		u.User = url.UserPassword("***", "***")
	} else {
		u.User = url.User("***")
	}
	return u.String()
}

// Browser 一次操作用的浏览器：进程组和临时 profile 都归它。
type Browser struct {
	rod     *rod.Browser
	process *pipeProcess
	profile string
	once    sync.Once
}

// 没给 -bin（本地开发）时照旧用 rod 下载的 Chromium。
var downloadBrowser = func() (string, error) { return launcher.NewBrowser().Get() }

// PrefetchChromium 下载并校验一次 Chromium，返回可执行文件路径。
// 只在安装或换二进制时运行一次：rod 的下载锁端口和 --no-sandbox 校验进程只出现在这一刻。
func PrefetchChromium() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.Wrap(err, "find home directory")
	}
	managed := launcher.NewBrowser()
	managed.Hosts = []launcher.Host{launcher.HostGoogle}
	managed.RootDir = filepath.Join(home, ".cache", "rod", "browser")
	managed.Logger = log.New(os.Stderr, "[launcher.Browser]", log.LstdFlags) // stdout 只留路径
	return managed.Get()
}

func buildCommand(binary, profile string, headless bool, proxy string) *exec.Cmd {
	args := []string{
		"--remote-debugging-pipe",
		"--user-data-dir=" + profile,
		"--user-agent=" + userAgent,
		"--use-mock-keychain",
		"--password-store=basic",
		"--no-first-run",
		"--no-default-browser-check",
	}
	if headless {
		args = append(args, "--headless=new")
	}
	if proxy != "" {
		args = append(args, "--proxy-server="+proxy)
	}
	return exec.Command(binary, args...)
}

// NewBrowser 启动浏览器并注入登录 cookie。ctx 是这次操作的 context：它结束时浏览器随之结束。
func NewBrowser(ctx context.Context, headless bool, options ...Option) (*Browser, error) {
	cfg := &browserConfig{}
	for _, opt := range options {
		opt(cfg)
	}
	binary := cfg.binPath
	if binary == "" {
		downloaded, err := downloadBrowser()
		if err != nil {
			return nil, errors.Wrap(err, "get chromium")
		}
		binary = downloaded
	}

	// Read proxy from environment variable
	proxy := os.Getenv("XHS_PROXY")
	if proxy != "" {
		logrus.Infof("Using proxy: %s", maskProxyCredentials(proxy))
	}

	profile, err := os.MkdirTemp("", "xhs-profile-")
	if err != nil {
		return nil, errors.Wrap(err, "create browser profile")
	}
	process, err := startPipeProcess(ctx, buildCommand(binary, profile, headless, proxy))
	if err != nil {
		_ = os.RemoveAll(profile)
		return nil, errors.Wrap(err, "start browser")
	}
	b := &Browser{process: process, profile: profile}

	quiet := log.New(io.Discard, "", 0) // CDP 消息里有 cookie，不写日志
	client := cdp.New().Logger(quiet).Start(process.transport)
	b.rod = rod.New().Context(ctx).ControlURL("").Monitor("").Trace(false).Logger(quiet).Client(client)
	if err := b.rod.Connect(); err != nil {
		b.Close()
		return nil, errors.Wrap(startupError(ctx, err), "connect browser")
	}
	if err := loadCookies(b.rod); err != nil {
		b.Close()
		return nil, errors.Wrap(startupError(ctx, err), "set cookies")
	}
	return b, nil
}

// context 结束导致的失败要报成超时 / 取消，而不是管道错误。
func startupError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

func loadCookies(b *rod.Browser) error {
	data, err := cookies.NewLoadCookie(cookies.GetCookiesFilePath()).LoadCookies()
	if err != nil {
		logrus.Warnf("failed to load cookies: %v", err)
		return nil
	}
	var stored []*proto.NetworkCookie
	if err := json.Unmarshal(data, &stored); err != nil {
		logrus.Warnf("failed to unmarshal cookies: %v", err)
		return nil
	}
	if len(stored) == 0 {
		return nil
	}
	return b.SetCookies(proto.CookiesToParams(stored))
}

// NewPage 返回带 stealth 的新页面。
func (b *Browser) NewPage() *rod.Page {
	return stealth.MustPage(b.rod)
}

// Close 结束浏览器（整个进程组）并删掉临时 profile。cookie 在这之前已经存好，profile 里没有要留的东西。
func (b *Browser) Close() {
	b.once.Do(func() {
		if err := b.process.Close(); err != nil {
			logrus.Warnf("close browser: %v", err)
		}
		if err := os.RemoveAll(b.profile); err != nil {
			logrus.Warnf("remove browser profile: %v", err)
		}
	})
}
