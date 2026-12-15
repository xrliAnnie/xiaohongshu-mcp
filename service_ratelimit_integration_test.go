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
