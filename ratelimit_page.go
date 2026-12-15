package main

import (
	"context"
	"net/url"
	"strings"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	"github.com/xpzouying/xiaohongshu-mcp/configs"
)

// watchPlatformLimit 监听页面的网络响应：站点自己的域出现 461/429 时调 onLimit(状态码)。
// 必须在页面开始导航之前调用，否则会漏掉最早的请求。返回的 stop 取消监听并等监听协程退出，
// stop 返回后不会再有回调；ctx 先结束时监听同样停止。
func watchPlatformLimit(ctx context.Context, page *rod.Page, onLimit func(status int)) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	base := configs.BaseURL()
	// EachEvent 在这里同步打开 Network 域，返回的 wait 放到后台跑。
	wait := page.Context(ctx).EachEvent(func(e *proto.NetworkResponseReceived) {
		if e.Response != nil && isPlatformLimit(e.Response.Status, e.Response.URL, base) {
			onLimit(e.Response.Status)
		}
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		wait()
	}()
	return func() {
		cancel()
		<-done
	}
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
