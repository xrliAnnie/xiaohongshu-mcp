package main

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	"github.com/xpzouying/xiaohongshu-mcp/configs"
)

// fenceTimeout 是冲刷请求最多等多久；等不到（页面已崩溃、脚本被拦）就放弃冲刷，不拖住收尾。
const fenceTimeout = 2 * time.Second

var fenceSeq atomic.Int64

// platformWatch 监听一个页面的网络响应，站点自己的域出现 461/429 时回调。
type platformWatch struct {
	page     *rod.Page
	cancel   context.CancelFunc
	done     chan struct{}
	fence    chan struct{} // 冲刷用的请求出现在事件流里时关闭
	fenceURL string
}

// watchPlatformLimit 开始监听页面的网络响应：站点自己的域出现 461/429 时调 onLimit(状态码)。
// onCrash 非 nil 时，同一个监听里渲染进程崩溃会调它（只有搜索传）。
// 必须在页面开始导航之前调用，否则会漏掉最早的请求。读完后依次调 stop（冲刷并取消监听）、
// 关页面和浏览器、wait（等监听协程退出）。
//
// 监听的生命周期只由 stop 决定，不跟读取的 ctx：读取超时或调用方取消时，管线里已经发出的
// 461 事件仍要处理完。保证的范围：浏览器还活着、冲刷请求在 fenceTimeout 内回来时，stop 返回前
// Chrome 已发出的响应事件都已处理；浏览器崩溃、DevTools 通道阻塞、冲刷请求被页面拦住时，
// 放弃冲刷，不保证。
func watchPlatformLimit(ctx context.Context, page *rod.Page, onLimit func(status int), onCrash func()) *platformWatch {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	w := &platformWatch{
		page:     page.Context(context.WithoutCancel(ctx)),
		cancel:   cancel,
		done:     make(chan struct{}),
		fence:    make(chan struct{}),
		fenceURL: fmt.Sprintf("data:text/plain,fly7828-fence-%d", fenceSeq.Add(1)),
	}
	base := configs.BaseURL()
	var fenced sync.Once
	callbacks := []any{
		func(e *proto.NetworkResponseReceived) {
			if e.Response != nil && isPlatformLimit(e.Response.Status, e.Response.URL, base) {
				onLimit(e.Response.Status)
			}
		},
		func(e *proto.NetworkRequestWillBeSent) {
			if e.Request != nil && e.Request.URL == w.fenceURL {
				fenced.Do(func() { close(w.fence) })
			}
		},
	}
	if onCrash != nil {
		callbacks = append(callbacks, func(*proto.InspectorTargetCrashed) { onCrash() })
	}
	// EachEvent 在这里同步打开对应的域，返回的 wait 放到后台跑。
	wait := page.Context(ctx).EachEvent(callbacks...)
	go func() {
		defer close(w.done)
		wait()
	}()
	return w
}

// stop 先冲刷再取消监听。事件从 Chrome 到回调要经过几级异步队列，直接取消会丢掉已经发出、还没
// 处理的响应事件；所以让页面发一个只有我们认得的 data: 请求（不出网），等它的 requestWillBeSent
// 回到回调：Chrome 按发生顺序发事件，此前发出的响应事件都已处理完。最多等 fenceTimeout。
func (w *platformWatch) stop() <-chan struct{} {
	// 放后台：浏览器卡住时 CDP 写可能阻塞，不能拖住收尾；浏览器关掉后它会自己返回。
	flushed := make(chan struct{})
	go func() {
		defer close(flushed)
		page := w.page.Timeout(fenceTimeout)
		defer page.CancelTimeout()
		_, _ = page.Eval(`(u) => fetch(u).then(() => {}, () => {})`, w.fenceURL)
	}()
	timer := time.NewTimer(fenceTimeout)
	defer timer.Stop()
	select {
	case <-w.fence:
	case <-timer.C:
	}
	w.cancel()
	return flushed
}

// wait 等监听协程退出，之后不会再有回调。要在浏览器关掉之后调：rod 取消监听时会发一条
// Network.disable，浏览器卡住时这条写会阻塞，关浏览器能让它返回。
func (w *platformWatch) wait() {
	<-w.done
}

// isPlatformLimit 判断一个响应是不是小红书的限流：状态码是 461（风控）或 429（Too Many Requests），
// 且请求发往站点自己的域（含子域，如 API 主机）；第三方统计域的 429 不算。
func isPlatformLimit(status int, rawURL, baseURL string) bool {
	if status != 461 && status != 429 {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := u.Hostname()
	for _, domain := range platformDomains(baseURL) {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

// platformDomains 是站点族的域：xiaohongshu.com、rednote.com（Rednote 的 API 可能在任一个），
// 加上 XHS_BASE_URL 指向的主机（本地假服务测试用）。
func platformDomains(baseURL string) []string {
	domains := []string{"xiaohongshu.com", "rednote.com"}
	if u, err := url.Parse(baseURL); err == nil {
		if host := strings.TrimPrefix(u.Hostname(), "www."); host != "" {
			domains = append(domains, host)
		}
	}
	return domains
}
