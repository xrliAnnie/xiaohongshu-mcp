//go:build integration && darwin

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	"github.com/stretchr/testify/require"
	"github.com/xpzouying/xiaohongshu-mcp/xiaohongshu"
)

// 站点回 461：真浏览器收到后，这次读取要尽快结束并返回限流原因，后面的读取不再发请求。
func TestServiceReadPausesOn461(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(461)
		_, _ = w.Write([]byte("<!doctype html><html><body>risk control fixture</body></html>"))
	}))
	t.Cleanup(server.Close)
	configureBrowserTestEnvironment(t, server.URL)

	svc := NewXiaohongshuService()
	svc.reads = NewReadGate(ReadLimits{GapMin: 0, GapMax: 0, HourlyMax: 20, Pause: time.Minute})

	start := time.Now()
	_, err := svc.SearchFeeds(context.Background(), "461-fixture", 1)
	elapsed := time.Since(start)

	var le *ReadLimitError
	if !errors.As(err, &le) || le.Kind != ReadLimitPaused || le.Status != 461 {
		t.Fatalf("第一次读取的错误 = %v，want 小红书限流 461 的暂停错误", err)
	}
	if !strings.Contains(err.Error(), "小红书限流 461，已暂停到") {
		t.Fatalf("原因文字不清楚: %s", err.Error())
	}
	if elapsed > 30*time.Second {
		t.Fatalf("收到 461 后应当很快结束，实际 %s（读取自己的超时是 %s）", elapsed, shortBrowserOperationTimeout)
	}
	t.Logf("第一次读取 %s 后返回: %v", elapsed.Round(time.Millisecond), err)

	seen := requests.Load()
	start = time.Now()
	_, err = svc.ListFeeds(context.Background())
	if !errors.As(err, &le) || le.Kind != ReadLimitPaused {
		t.Fatalf("暂停期内的第二次读取 = %v，want 暂停错误", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("暂停期内应立即返回，实际 %s", time.Since(start))
	}
	if got := requests.Load(); got != seen {
		t.Fatalf("暂停期内又发了 %d 个请求到站点", got-seen)
	}
}

// 每个读取方法读到 461 时，调用方都要拿到限流原因：不管该路径是返回普通错误、返回部分数据，
// 还是在 rod 的 Must* 里 panic（评审 R1-2）。
func TestServiceEveryReadSurfaces461(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(461)
		_, _ = w.Write([]byte("<!doctype html><html><body>risk control fixture</body></html>"))
	}))
	t.Cleanup(server.Close)
	configureBrowserTestEnvironment(t, server.URL)

	reads := map[string]func(*XiaohongshuService) error{
		"ListFeeds": func(s *XiaohongshuService) error {
			_, err := s.ListFeeds(context.Background())
			return err
		},
		"SearchFeeds": func(s *XiaohongshuService) error {
			_, err := s.SearchFeeds(context.Background(), "461-fixture", 1)
			return err
		},
		"GetFeedDetail": func(s *XiaohongshuService) error {
			_, err := s.GetFeedDetail(context.Background(), "6b1bbc10000000002a00d3c8", "token", false)
			return err
		},
		"UserProfile": func(s *XiaohongshuService) error {
			_, err := s.UserProfile(context.Background(), "59c126f351783a3b0b4ff5b9", "token")
			return err
		},
		"GetMyProfile": func(s *XiaohongshuService) error {
			_, err := s.GetMyProfile(context.Background())
			return err
		},
		"ListCollections": func(s *XiaohongshuService) error {
			_, err := s.ListCollections(context.Background(), 5)
			return err
		},
		"GetCollectionContent": func(s *XiaohongshuService) error {
			_, err := s.GetCollectionContent(context.Background(), "5f0000000000000000000000", 5)
			return err
		},
		"ListSavedContent": func(s *XiaohongshuService) error {
			_, err := s.ListSavedContent(context.Background(), 5)
			return err
		},
	}
	for name, read := range reads {
		t.Run(name, func(t *testing.T) {
			svc := NewXiaohongshuService()
			svc.reads = NewReadGate(ReadLimits{GapMin: 0, GapMax: 0, HourlyMax: 20, Pause: time.Minute})

			start := time.Now()
			var err error
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("%s 在 461 下 panic，调用方拿不到限流原因: %v", name, r)
					}
				}()
				err = read(svc)
			}()
			t.Logf("%s 用时 %s: %v", name, time.Since(start).Round(time.Millisecond), err)

			var le *ReadLimitError
			if !errors.As(err, &le) || le.Kind != ReadLimitPaused || le.Status != 461 {
				t.Fatalf("%s 的结果 = %v，want 小红书限流 461 的暂停错误", name, err)
			}
		})
	}
}

// stop 之前 Chrome 已经发出、但回调还没处理的 461 事件，stop 返回前必须处理完（评审 R1-3）。
// 做法：第一个回调很慢，第二个 461 事件在管线里排队；另挂一个不被拖住的订阅，确认 Chrome 已把
// 两个响应都发出来之后才调 stop。
func TestWatchPlatformLimitProcessesPendingEventsBeforeItStops(t *testing.T) {
	var served atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<!doctype html><html><body>fixture</body></html>"))
			return
		}
		if r.URL.Path == "/favicon.ico" { // 浏览器自己会要，不能算进 461
			w.WriteHeader(404)
			return
		}
		served.Add(1)
		w.WriteHeader(461)
	}))
	t.Cleanup(server.Close)
	configureBrowserTestEnvironment(t, server.URL)

	b := newBrowser()
	defer b.Close()
	page := b.NewPage()
	defer page.Close()
	page.MustNavigate(server.URL).MustWaitLoad()

	var emitted atomic.Int32
	go page.EachEvent(func(e *proto.NetworkResponseReceived) {
		if e.Response != nil && e.Response.Status == 461 {
			emitted.Add(1)
		}
	})()

	// 读取的 ctx（超时或调用方取消）在 stop 之前就结束了：监听不能因此丢掉队列里的事件。
	readCtx, cancelRead := context.WithCancel(context.Background())
	var calls atomic.Int32
	w := watchPlatformLimit(readCtx, page, func(status int) {
		if calls.Add(1) == 1 {
			time.Sleep(500 * time.Millisecond) // 慢消费者：后面的事件在管线里排队
		}
	}, nil)

	page.MustEval(`() => { fetch('/a'); fetch('/b'); }`)
	waitFor(t, "站点回了两个 461", func() bool { return served.Load() == 2 })
	waitFor(t, "Chrome 发出两个 461 响应事件", func() bool { return emitted.Load() == 2 })

	cancelRead()
	w.stop()
	if got := calls.Load(); got != 2 {
		t.Fatalf("stop 返回时回调只处理了 %d 个 461 事件，want 2（排队的事件被丢了）", got)
	}
	w.wait()
}

func TestSearchReadSurfacesCleanupFailure(t *testing.T) {
	site := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(site.Close)
	configureBrowserTestEnvironment(t, site.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	trace := xiaohongshu.NewSearchTrace(0, 1, time.Now())
	svc := NewXiaohongshuService()
	err := svc.readPage(trace.Context(ctx), 30*time.Second, func(_ context.Context, page *rod.Page) error {
		// The read already produced its data. End this fixture's owned browser
		// before cleanup to make the outgoing page-close operation fail.
		_ = (proto.BrowserClose{}).Call(page.Browser())
		waitFor(t, "browser CDP stopped", func() bool {
			_, err := (proto.BrowserGetVersion{}).Call(page.Browser())
			return err != nil
		})
		return nil
	})
	require.ErrorContains(t, err, "关闭搜索页面")
	require.Contains(t, trace.Description(), "关闭页面")
	svc.reads.mu.Lock()
	defer svc.reads.mu.Unlock()
	require.False(t, svc.reads.busy)
	require.Len(t, svc.reads.slots, 1)
}
