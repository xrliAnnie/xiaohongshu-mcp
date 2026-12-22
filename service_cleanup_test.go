package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
	"github.com/xpzouying/xiaohongshu-mcp/configs"
	"github.com/xpzouying/xiaohongshu-mcp/xiaohongshu"
)

func TestRunWithPanicSafeCleanupContainsCleanupPanic(t *testing.T) {
	cleanupCalls := 0
	workCalls := 0

	runWithPanicSafeCleanup(func() {
		cleanupCalls++
		panic("cleanup failed")
	}, func() {
		workCalls++
	})

	if workCalls != 1 {
		t.Fatalf("work calls = %d, want 1", workCalls)
	}
	if cleanupCalls != 1 {
		t.Fatalf("cleanup calls = %d, want 1", cleanupCalls)
	}
}

func TestRunWithPanicSafeCleanupCleansAfterWorkPanic(t *testing.T) {
	cleanupCalls := 0

	runWithPanicSafeCleanup(func() {
		cleanupCalls++
	}, func() {
		panic("wait failed")
	})

	if cleanupCalls != 1 {
		t.Fatalf("cleanup calls = %d, want 1", cleanupCalls)
	}
}

func TestSearchCanceledDuringBrowserStartupReapsOwnedProcessBeforeHandoff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("COOKIES_PATH", filepath.Join(dir, "missing.json"))
	t.Setenv("XHS_PROXY", "http://127.0.0.1:32123")
	t.Setenv("XHS_FIXTURE_START", filepath.Join(dir, "started"))
	t.Setenv("XHS_FIXTURE_ARM", filepath.Join(dir, "armed"))
	bin := filepath.Join(dir, "fixture-browser")
	require.NoError(t, os.WriteFile(bin, []byte(`#!/bin/sh
printf '%s
' "$@" > "$XHS_FIXTURE_START"
: > "$XHS_FIXTURE_ARM"
exec /bin/sleep 600
`), 0700))
	old := configs.GetBinPath()
	configs.SetBinPath(bin)
	t.Cleanup(func() { configs.SetBinPath(old) })
	// 生产按 -headless=false 运行：搜索专用浏览器仍要用新版无头。
	oldHeadless := configs.IsHeadless()
	configs.InitHeadless(false)
	t.Cleanup(func() { configs.InitHeadless(oldHeadless) })

	gate, clock := newTestGate(t, DefaultReadLimits(), 20*time.Second)
	app := NewAppServer(&XiaohongshuService{reads: gate})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: http.Header{}}}
	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		result, _, _ := app.callSearchFeeds(ctx, req, SearchFeedsArgs{Keyword: "startup-fixture"})
		done <- result
	}()
	waitFor(t, "owned browser started", func() bool {
		_, err := os.Stat(filepath.Join(dir, "armed"))
		return err == nil
	})
	args, err := os.ReadFile(filepath.Join(dir, "started"))
	require.NoError(t, err)
	require.Contains(t, strings.Split(string(args), "\n"), "--headless=new")
	require.NotContains(t, strings.Split(string(args), "\n"), "--headless")
	for _, want := range []string{"--no-sandbox", "Chrome/124.0.0.0", "--proxy-server=http://127.0.0.1:32123"} {
		require.Contains(t, string(args), want)
	}
	var profile string
	for _, arg := range strings.Split(string(args), "\n") {
		if path, ok := strings.CutPrefix(arg, "--user-data-dir="); ok {
			profile = path
		}
	}
	require.DirExists(t, profile)
	cancel()
	select {
	case response := <-done:
		require.True(t, response.IsError)
		require.Contains(t, response.Content[0].(*mcp.TextContent).Text, "启动浏览器")
	case <-time.After(5 * time.Second):
		t.Fatal("search callback did not return")
	}
	waitFor(t, "search released after startup cancellation", func() bool {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return !gate.busy
	})
	require.NoDirExists(t, profile)

	mustBegin(t, gate)()
	require.Equal(t, []time.Duration{20 * time.Second}, clock.Sleeps())
	gate.mu.Lock()
	defer gate.mu.Unlock()
	require.Len(t, gate.slots, 2)
	require.Zero(t, gate.waiting)
}

// captureLogs 收集本用例期间的日志条目。
func captureLogs(t *testing.T) *logtest.Hook {
	t.Helper()
	hook := &logtest.Hook{}
	old := logrus.StandardLogger().ReplaceHooks(logrus.LevelHooks{})
	logrus.AddHook(hook)
	t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(old) })
	return hook
}

func rendererCrashLogged(logs *logtest.Hook) bool {
	for _, entry := range logs.AllEntries() {
		if entry.Data["event"] == "renderer" && entry.Data["outcome"] == "crashed" {
			return true
		}
	}
	return false
}

func chromiumDiagnostics(logs *logtest.Hook) (lines []string) {
	for _, entry := range logs.AllEntries() {
		if text, ok := entry.Data["diagnostic"].(string); ok && strings.HasPrefix(text, "chromium_errors=") {
			lines = append(lines, text)
		}
	}
	return lines
}

// searchBrowserFixture 起本机假站，让搜索专用浏览器用隔离资料和 mock 钥匙串，并记下浏览器进程号。
func searchBrowserFixture(t *testing.T, handler http.HandlerFunc) (siteURL, pidFile string) {
	t.Helper()
	if os.Getenv("XHS_BROWSER_TESTS") == "" {
		t.Skip("set XHS_BROWSER_TESTS=1 to run local browser fixtures")
	}
	bin := os.Getenv("XHS_TEST_BROWSER_BIN")
	if bin == "" {
		bin = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	}
	_, err := os.Stat(bin)
	require.NoError(t, err)
	site := httptest.NewServer(handler)
	t.Cleanup(site.Close)
	t.Cleanup(configs.InitBaseURL)
	t.Setenv("XHS_BASE_URL", site.URL)
	t.Setenv("XHS_PROXY", "")
	dir := t.TempDir()
	t.Setenv("COOKIES_PATH", filepath.Join(dir, "missing.json"))
	configs.InitBaseURL()
	pidFile = filepath.Join(dir, "pid")
	wrapper := filepath.Join(dir, "chrome")
	quoted := "'" + strings.ReplaceAll(bin, "'", `'\''`) + "'"
	require.NoError(t, os.WriteFile(wrapper, []byte("#!/bin/sh\necho $$ > '"+pidFile+"'\nexec "+quoted+" --use-mock-keychain --password-store=basic \"$@\"\n"), 0700))
	old := configs.GetBinPath()
	configs.SetBinPath(wrapper)
	t.Cleanup(func() { configs.SetBinPath(old) })
	return site.URL, pidFile
}

// crashRenderer 让渲染进程崩溃。用独立 ctx：读取可能已被取消，崩溃后 Chrome 也不一定回包。
func crashRenderer(page *rod.Page) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = proto.PageCrash{}.Call(page.Context(ctx))
}

// requireSearchReleased 核读取名额已交还、自有浏览器进程已退出、没有遗留的监听协程。
func requireSearchReleased(t *testing.T, gate *ReadGate, pidFile string) {
	t.Helper()
	gate.mu.Lock()
	busy := gate.busy
	gate.mu.Unlock()
	require.False(t, busy)
	raw, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	require.NoError(t, err)
	process, err := os.FindProcess(pid)
	require.NoError(t, err)
	require.Error(t, process.Signal(syscall.Signal(0)), "owned browser is still running")
	waitFor(t, "limit watcher exited", func() bool {
		stacks := make([]byte, 1<<20)
		return !strings.Contains(string(stacks[:runtime.Stack(stacks, true)]), "watchPlatformLimit")
	})
}

func blankPage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte("<!doctype html><body>fixture</body>"))
}

func TestSearchRendererCrashEndsReadImmediately(t *testing.T) {
	inFlight := make(chan struct{}, 1)
	site, pidFile := searchBrowserFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/in-flight" {
			inFlight <- struct{}{}
			return
		}
		blankPage(w, r)
	})
	logs := captureLogs(t)
	gate, _ := newTestGate(t, DefaultReadLimits(), 0)
	svc := &XiaohongshuService{reads: gate}
	trace := xiaohongshu.NewSearchTrace(0, 1, time.Now())
	run := &searchExecution{}
	ctx := context.WithValue(trace.Context(context.Background()), searchExecutionKey{}, run)
	var crashedAt time.Time

	err := svc.readPage(ctx, 90*time.Second, func(_ context.Context, page *rod.Page) error {
		if err := page.Navigate(site); err != nil {
			return err
		}
		trace.Step("查找筛选选项")
		crashed := make(chan struct{})
		go func() {
			defer close(crashed)
			select {
			case <-inFlight: // 脚本已经在页面里等回复
				crashedAt = time.Now()
				crashRenderer(page)
			case <-time.After(10 * time.Second):
			}
		}()
		own := page.Timeout(60 * time.Second)
		defer own.CancelTimeout()
		_, err := own.Eval(`() => new Promise(() => { fetch('/in-flight') })`)
		<-crashed
		if err != nil {
			return fmt.Errorf("查找筛选选项: %w", err)
		}
		return nil
	})

	require.Less(t, time.Since(crashedAt), 5*time.Second)
	require.Error(t, err)
	require.True(t, strings.HasPrefix(err.Error(), "页面渲染进程崩溃: 查找筛选选项"), err.Error())
	require.True(t, rendererCrashLogged(logs))
	require.True(t, run.crashed.Load(), "MCP reply must see the crash")
	lines := chromiumDiagnostics(logs)
	require.Len(t, lines, 1)
	t.Log(lines[0]) // 记录真 Chromium 崩溃时写了什么，不作判据
	requireSearchReleased(t, gate, pidFile)
}

func TestSearchRateLimitOutranksRendererCrash(t *testing.T) {
	site, pidFile := searchBrowserFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/limit" {
			w.WriteHeader(461)
			return
		}
		blankPage(w, r)
	})
	logs := captureLogs(t)
	gate, _ := newTestGate(t, DefaultReadLimits(), 0)
	svc := &XiaohongshuService{reads: gate}
	trace := xiaohongshu.NewSearchTrace(0, 1, time.Now())

	err := svc.readPage(trace.Context(context.Background()), 90*time.Second, func(ctx context.Context, page *rod.Page) error {
		if err := page.Navigate(site); err != nil {
			return err
		}
		_, _ = page.Eval(`() => { fetch('/limit') }`)
		select {
		case <-ctx.Done(): // 461 已处理，读取被取消
		case <-time.After(5 * time.Second):
			return errors.New("461 did not cancel the read")
		}
		crashRenderer(page)
		waitFor(t, "renderer crash event", func() bool { return rendererCrashLogged(logs) })
		return ctx.Err()
	})

	var limit *ReadLimitError
	require.ErrorAs(t, err, &limit)
	require.Equal(t, 461, limit.Status)
	_, err = gate.Begin(context.Background())
	require.ErrorAs(t, err, &limit, "pause must still apply")
	var limitLogged bool
	for _, entry := range logs.AllEntries() {
		limitLogged = limitLogged || strings.Contains(entry.Message, "小红书限流 461")
	}
	require.True(t, limitLogged)
	require.True(t, rendererCrashLogged(logs))
	requireSearchReleased(t, gate, pidFile)
}

func TestSearchResultKeptWhenRendererCrashesAfterRead(t *testing.T) {
	site, pidFile := searchBrowserFixture(t, blankPage)
	logs := captureLogs(t)
	gate, _ := newTestGate(t, DefaultReadLimits(), 0)
	svc := &XiaohongshuService{reads: gate}
	trace := xiaohongshu.NewSearchTrace(0, 1, time.Now())

	err := svc.readPage(trace.Context(context.Background()), 90*time.Second, func(_ context.Context, page *rod.Page) error {
		if err := page.Navigate(site); err != nil {
			return err
		}
		crashRenderer(page)
		waitFor(t, "renderer crash event", func() bool { return rendererCrashLogged(logs) })
		return nil
	})

	require.NoError(t, err)
	require.Empty(t, chromiumDiagnostics(logs), "successful reads do not log Chromium errors")
	requireSearchReleased(t, gate, pidFile)
}

// 崩溃原因只包 fn 自己的错误：fn 成功后收尾出错，收尾错误保持原样。
func TestSearchCleanupErrorAfterSuccessfulReadKeepsItsMessage(t *testing.T) {
	site, pidFile := searchBrowserFixture(t, blankPage)
	logs := captureLogs(t)
	gate, _ := newTestGate(t, DefaultReadLimits(), 0)
	svc := &XiaohongshuService{reads: gate}
	trace := xiaohongshu.NewSearchTrace(0, 1, time.Now())

	err := svc.readPage(trace.Context(context.Background()), 90*time.Second, func(_ context.Context, page *rod.Page) error {
		if err := page.Navigate(site); err != nil {
			return err
		}
		crashRenderer(page)
		waitFor(t, "renderer crash event", func() bool { return rendererCrashLogged(logs) })
		owner := page.Browser().Context(context.Background()) // 读取的 ctx 已随崩溃取消
		_ = (proto.BrowserClose{}).Call(owner)                // 让随后的关页面失败
		waitFor(t, "browser CDP stopped", func() bool {
			_, err := (proto.BrowserGetVersion{}).Call(owner)
			return err != nil
		})
		return nil
	})

	require.ErrorContains(t, err, "关闭搜索页面")
	require.NotContains(t, err.Error(), "页面渲染进程崩溃")
	requireSearchReleased(t, gate, pidFile)
}

// killRenderers 像系统内存不足那样直接杀掉本用例浏览器自己的渲染进程。
func killRenderers(page *rod.Page) {
	info, err := proto.SystemInfoGetProcessInfo{}.Call(page.Browser().Context(context.Background()))
	if err != nil {
		return // 没杀掉时用例会因为没有崩溃日志而失败
	}
	for _, process := range info.ProcessInfo {
		if process.Type != "renderer" {
			continue
		}
		if renderer, err := os.FindProcess(process.ID); err == nil {
			_ = renderer.Kill()
		}
	}
}

func partialPaginationLogged(logs *logtest.Hook) bool {
	for _, entry := range logs.AllEntries() {
		if entry.Data["event"] == "pagination" && entry.Data["outcome"] == "inner_timeout_partial" {
			return true
		}
	}
	return false
}

// 翻页中渲染进程没了：已经拿到的真实笔记按部分结果返回（和内层超时一样），没有真实笔记才算失败。
func TestSearchKeepsNotesWhenRendererDiesDuringPagination(t *testing.T) {
	const notes = `Array.from({length:6}, (_,i) => ({id:'note-'+i, noteCard:{type:'normal'}}))`
	for _, tc := range []struct {
		name, feeds, scroll string
		die                 func(*rod.Page)
		want                int
	}{
		{"killed while waiting for the next batch", notes, "undefined", killRenderers, 6},
		{"crashed while a page call is waiting", notes, "new Promise(() => {})", crashRenderer, 6},
		{"killed before any real note", `[{id:'related-query'}]`, "undefined", killRenderers, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scrolled := make(chan struct{}, 1)
			_, pidFile := searchBrowserFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/scrolled" {
					select {
					case scrolled <- struct{}{}:
					default:
					}
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				fmt.Fprintf(w, `<!doctype html><script>
window.__INITIAL_STATE__ = {search: {state: {value: 'success'}, feeds: {value: %s}}};
window.scrollBy = () => { fetch('/scrolled'); return %s; };
</script>`, tc.feeds, tc.scroll)
			})
			logs := captureLogs(t)
			gate, _ := newTestGate(t, DefaultReadLimits(), 0)
			svc := &XiaohongshuService{reads: gate}
			trace := xiaohongshu.NewSearchTrace(0, 1, time.Now())
			var diedAt time.Time
			var feeds []xiaohongshu.Feed

			err := svc.readPage(trace.Context(context.Background()), 90*time.Second, func(ctx context.Context, page *rod.Page) (err error) {
				died := make(chan struct{})
				go func() {
					defer close(died)
					select {
					case <-scrolled: // 首批已读到，正在翻页
						diedAt = time.Now()
						tc.die(page)
					case <-time.After(20 * time.Second):
					}
				}()
				feeds, err = xiaohongshu.NewSearchAction(page).Search(ctx, "fixture", 12)
				<-died
				return err
			})

			require.True(t, rendererCrashLogged(logs))
			require.Less(t, time.Since(diedAt), 10*time.Second)
			require.Len(t, feeds, tc.want)
			require.Equal(t, tc.want > 0, partialPaginationLogged(logs))
			if tc.want > 0 {
				require.NoError(t, err)
				require.Equal(t, "note-0", feeds[0].ID)
				require.Empty(t, chromiumDiagnostics(logs))
			} else {
				require.ErrorContains(t, err, "页面渲染进程崩溃: ")
			}
			requireSearchReleased(t, gate, pidFile)
		})
	}
}

// 假 Chromium 写几行报错、留一个子进程占着 stderr 后退出：走管道的话 Wait 要等子进程。
func TestSearchBrowserStartupFailureReportsChromiumErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("COOKIES_PATH", filepath.Join(dir, "missing.json"))
	t.Setenv("XHS_PROXY", "")
	childFile := filepath.Join(dir, "child")
	t.Setenv("XHS_FIXTURE_CHILD", childFile)
	t.Cleanup(func() {
		if raw, err := os.ReadFile(childFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
				if child, err := os.FindProcess(pid); err == nil {
					_ = child.Kill()
				}
			}
		}
	})
	bin := filepath.Join(dir, "fixture-browser")
	require.NoError(t, os.WriteFile(bin, []byte(`#!/bin/sh
echo '[1:2:1222/010203.000001:ERROR:/Users/fixture-secret/gpu_process_host.cc(12)] fixture-secret' >&2
echo '[1:2:1222/010203.000002:INFO:noise.cc(1)] fixture-secret' >&2
echo '[1:2:1222/010203.000003:FATAL:render_process.cc(34)] fixture-secret' >&2
/bin/sleep 30 &
echo $! > "$XHS_FIXTURE_CHILD"
exit 1
`), 0700))
	old := configs.GetBinPath()
	configs.SetBinPath(bin)
	t.Cleanup(func() { configs.SetBinPath(old) })
	logs := captureLogs(t)
	gate, _ := newTestGate(t, DefaultReadLimits(), 0)
	app := NewAppServer(&XiaohongshuService{reads: gate})

	start := time.Now()
	result, _, err := app.callSearchFeeds(context.Background(), nil, SearchFeedsArgs{Keyword: "startup-fixture"})
	require.NoError(t, err)
	require.Less(t, time.Since(start), 10*time.Second)
	require.True(t, result.IsError)
	require.Contains(t, result.Content[0].(*mcp.TextContent).Text, "启动搜索浏览器")
	require.Equal(t, []string{"chromium_errors=ERROR:gpu_process_host.cc(12),FATAL:render_process.cc(34)"}, chromiumDiagnostics(logs))
	waitFor(t, "read slot released", func() bool {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return !gate.busy
	})
	profiles, err := filepath.Glob(filepath.Join(dir, "rod", "user-data", "*"))
	require.NoError(t, err)
	require.Empty(t, profiles)
}
