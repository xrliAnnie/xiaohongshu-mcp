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
