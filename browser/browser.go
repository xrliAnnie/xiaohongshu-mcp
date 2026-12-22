package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/launcher/flags"
	"github.com/go-rod/rod/lib/proto"
	"github.com/go-rod/stealth"
	"net/url"
	"os"

	"github.com/sirupsen/logrus"
	"github.com/xpzouying/headless_browser"
	"github.com/xpzouying/xiaohongshu-mcp/cookies"
)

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

func browserOptions(headless bool, options ...Option) []headless_browser.Option {
	cfg := &browserConfig{}
	for _, opt := range options {
		opt(cfg)
	}

	opts := []headless_browser.Option{
		headless_browser.WithHeadless(headless),
	}
	if cfg.binPath != "" {
		opts = append(opts, headless_browser.WithChromeBinPath(cfg.binPath))
	}

	// Read proxy from environment variable
	if proxy := os.Getenv("XHS_PROXY"); proxy != "" {
		opts = append(opts, headless_browser.WithProxy(proxy))
		logrus.Infof("Using proxy: %s", maskProxyCredentials(proxy))
	}

	// 加载 cookies
	cookiePath := cookies.GetCookiesFilePath()
	cookieLoader := cookies.NewLoadCookie(cookiePath)

	if data, err := cookieLoader.LoadCookies(); err == nil {
		opts = append(opts, headless_browser.WithCookies(string(data)))
		logrus.Debugf("loaded cookies from filesuccessfully")
	} else {
		logrus.Warnf("failed to load cookies: %v", err)
	}

	return opts
}

func NewBrowser(headless bool, options ...Option) *headless_browser.Browser {
	return headless_browser.New(browserOptions(headless, options...)...)
}

// SearchBrowser owns the process handle and the CDP connection for one search.
type SearchBrowser struct {
	browser        *rod.Browser
	profile        string
	cancel         context.CancelFunc
	exited         chan struct{}
	watchDone      chan struct{}
	waitErr        error          // published by exited
	chromiumErrors ChromiumErrors // 进程退出后由 wait 读出
}

// ChromiumErrors 是 Chromium 自己报过的 ERROR / FATAL 位置；启动失败时附在返回的错误后面。
type ChromiumErrors string

func (e ChromiumErrors) Error() string { return "chromium_errors=" + string(e) }

// ChromiumErrors 在 Close 之后返回本次浏览器报过的错误位置。
func (b *SearchBrowser) ChromiumErrors() ChromiumErrors { return b.chromiumErrors }

// Chromium 的报错直接写进本次临时资料目录里的这个文件，随目录一起删除。
const chromiumLogName, chromiumLogTail = "chromium-stderr.log", 64 << 10

// 日志行头是 [进程:线程:时间:级别:源文件(行号)]。只取级别、文件名和行号；
// 消息正文和目录可能带网址、搜索词、本机路径，一律不留。
var chromiumErrorLine = regexp.MustCompile(`(?m)^\[[^\]\n]*:(ERROR|FATAL):(?:[^\]\n]*/)?([A-Za-z0-9_.-]+\.(?:cc|cpp|c|h|mm|m)\(\d+\))\]`)

// chromiumErrors 整理日志尾部，最多留最后 8 条。
func chromiumErrors(log []byte) string {
	var found []string
	for _, match := range chromiumErrorLine.FindAllSubmatch(log, -1) {
		found = append(found, string(match[1])+":"+string(match[2]))
	}
	if len(found) == 0 {
		return "none"
	}
	return strings.Join(found[max(0, len(found)-8):], ",")
}

func readChromiumErrors(path string) ChromiumErrors {
	file, err := os.Open(path)
	if err != nil {
		return "unreadable"
	}
	defer file.Close()
	_, _ = file.Seek(-chromiumLogTail, io.SeekEnd) // 文件不足 64 KiB 时报错、位置不动，从头读
	data, err := io.ReadAll(io.LimitReader(file, chromiumLogTail))
	if err != nil {
		return "unreadable"
	}
	return ChromiumErrors(chromiumErrors(data))
}

// This is headless_browser v0.3.0's existing launcher recipe. Keep the process
// handle here because launcher.Kill uses a numeric PID and Launch can block
// in the leakless handshake or uncancellable /json/version request.
func searchLauncher(ctx context.Context, cfg headless_browser.Config) *launcher.Launcher {
	l := launcher.New().Context(ctx).
		HeadlessNew(cfg.Headless). // 新版无头和有头是同一套浏览器代码
		Set("--no-sandbox").
		Set("user-agent", cfg.UserAgent).
		RemoteDebuggingPort(0)
	if cfg.ChromeBinPath != "" {
		l.Bin(cfg.ChromeBinPath)
	}
	if cfg.Proxy != "" {
		l.Proxy(cfg.Proxy)
	}
	return l
}

func NewSearchBrowser(ctx context.Context, headless bool, diagnosticAndFence time.Duration, options ...Option) (browser *SearchBrowser, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg := headless_browser.Config{
		UserAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36",
	}
	for _, opt := range browserOptions(headless, options...) {
		opt(&cfg)
	}

	startup, cancelStartup := context.WithCancel(ctx)
	defer cancelStartup()
	l := searchLauncher(startup, cfg)
	bin := l.Get(flags.Bin)
	if bin == "" {
		b := launcher.NewBrowser()
		b.Context = startup
		bin = b.BinPath()
		if _, statErr := os.Stat(bin); errors.Is(statErr, os.ErrNotExist) {
			if path, found := launcher.LookPath(); found {
				bin = path
			} else if err := b.Download(); err != nil {
				return nil, err
			}
		}
	}
	if err := startup.Err(); err != nil {
		return nil, err
	}
	dir := filepath.Join(os.TempDir(), "rod", "user-data")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	profile, err := os.MkdirTemp(dir, "search-")
	if err != nil {
		return nil, err
	}
	// Startup may end before response cleanup. Keep the process through the
	// existing diagnostic/fence windows once connected; Close joins its exit.
	lifetime, interrupt := context.WithCancel(context.WithoutCancel(ctx))
	owner := &SearchBrowser{profile: profile, cancel: interrupt, exited: make(chan struct{}), watchDone: make(chan struct{})}
	cmd := exec.CommandContext(lifetime, bin, l.UserDataDir(profile).FormatArgs()...)
	// 必须是 *os.File：走管道时 Wait 要等继承了 stderr 的子进程，名额会交不回去。
	stderr, err := os.OpenFile(filepath.Join(profile, chromiumLogName), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		interrupt()
		return nil, errors.Join(err, os.RemoveAll(profile))
	}
	cmd.Stderr = stderr
	err = cmd.Start()
	_ = stderr.Close() // 之后只有 Chromium 持有
	if err != nil {
		interrupt()
		return nil, errors.Join(err, os.RemoveAll(profile))
	}
	go func() {
		defer close(owner.exited)
		owner.waitErr = cmd.Wait()
	}()
	go func() {
		defer close(owner.watchDone)
		select {
		case <-lifetime.Done():
			return
		case <-ctx.Done():
		}
		timer := time.NewTimer(diagnosticAndFence)
		defer timer.Stop()
		select {
		case <-lifetime.Done():
		case <-timer.C:
			interrupt()
		}
	}()
	defer func() {
		if browser == nil {
			interrupt()
			_, cleanupErr := owner.wait()
			err = errors.Join(err, owner.chromiumErrors, cleanupErr)
		}
	}()

	endpoint, err := owner.debuggerURL(startup)
	if err != nil {
		return nil, err
	}
	ws := &cdp.WebSocket{Dialer: searchDialer{lifetime}}
	if err := ws.Connect(startup, endpoint, nil); err != nil {
		return nil, err
	}
	owner.browser = rod.New().Context(lifetime).Client(searchCDP{cdp.New().Start(ws)}).Trace(cfg.Trace)
	if err := owner.browser.Connect(); err != nil {
		return nil, err
	}
	if cfg.Cookies != "" {
		var stored []*proto.NetworkCookie
		if err := json.Unmarshal([]byte(cfg.Cookies), &stored); err != nil {
			logrus.Warn("failed to unmarshal search cookies")
		} else if err := owner.browser.Context(startup).SetCookies(proto.CookiesToParams(stored)); err != nil {
			return nil, err
		}
	}
	if err := startup.Err(); err != nil {
		return nil, err
	}
	return owner, nil
}

func (b *SearchBrowser) debuggerURL(ctx context.Context) (string, error) {
	// Chromium publishes this file once the random debugging port is ready.
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		data, err := os.ReadFile(filepath.Join(b.profile, "DevToolsActivePort"))
		if err == nil {
			port, path, _ := strings.Cut(string(data), "\n")
			if _, err := strconv.ParseUint(port, 10, 16); err == nil && strings.HasPrefix(path, "/devtools/browser/") {
				return "ws://127.0.0.1:" + port + strings.TrimSpace(path), nil
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-b.exited:
			return "", fmt.Errorf("浏览器在调试端口就绪前退出 (异常退出=%t)", b.waitErr != nil)
		case <-ticker.C:
		}
	}
}

// Rod's CDP client sends the command before selecting on ctx.Done.
type searchCDP struct{ *cdp.Client }

func (c searchCDP) Call(ctx context.Context, session, method string, params any) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.Client.Call(ctx, session, method, params)
}

// Rod's websocket handshake and writes can block outside the CDP request
// context. Closing the owned socket makes those operations return as well.
type searchDialer struct{ lifetime context.Context }

func (d searchDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
	if err == nil {
		context.AfterFunc(d.lifetime, func() { _ = conn.Close() })
	}
	return conn, err
}

func (b *SearchBrowser) NewPage(ctx context.Context) (*rod.Page, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return stealth.Page(b.browser.Context(ctx))
}

// Close gives Chromium a chance to exit normally, then interrupts only this
// owned process. The worker cannot release its read slot until wait returns.
func (b *SearchBrowser) Close(ctx context.Context, waitStep func()) error {
	defer b.cancel()
	var closeErr error
	if ctx.Err() == nil {
		closeErr = b.browser.Context(ctx).Close()
	}
	if closeErr == nil {
		waitStep()
		select {
		case <-b.exited:
		case <-ctx.Done():
			b.cancel()
		}
	} else {
		b.cancel()
	}
	waitErr, cleanupErr := b.wait()
	if ctx.Err() != nil {
		return errors.Join(ctx.Err(), cleanupErr)
	}
	return errors.Join(closeErr, waitErr, cleanupErr)
}

func (b *SearchBrowser) wait() (waitErr, cleanupErr error) {
	<-b.exited
	b.cancel()
	<-b.watchDone
	b.chromiumErrors = readChromiumErrors(filepath.Join(b.profile, chromiumLogName))
	// An interrupted process has still been reaped. A graceful abnormal
	// exit is reported instead of returning data from an incomplete read.
	return b.waitErr, os.RemoveAll(b.profile)
}
