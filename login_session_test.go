package main

// §4.9 扫码登录例外：取到二维码就返回，浏览器要活到后台等扫码结束。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeLogin struct {
	sessionCtx context.Context
	loggedIn   bool
	fetchErr   error
	fetchCtx   context.Context
	scan       chan bool

	mu            sync.Mutex
	saved, closed int
}

func (f *fakeLogin) fetchQrcode(ctx context.Context) (string, bool, error) {
	f.fetchCtx = ctx
	return "data:image/png;base64,AAAA", f.loggedIn, f.fetchErr
}

func (f *fakeLogin) waitForLogin(ctx context.Context) bool {
	select {
	case ok := <-f.scan:
		return ok
	case <-ctx.Done():
		return false
	}
}

func (f *fakeLogin) save() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saved++
	return nil
}

func (f *fakeLogin) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
}

func (f *fakeLogin) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.saved, f.closed
}

func loginService(fake *fakeLogin) *XiaohongshuService {
	return &XiaohongshuService{openLogin: func(ctx context.Context) (loginSession, error) {
		fake.sessionCtx = ctx
		return fake, nil
	}}
}

func TestGetLoginQrcodeKeepsTheBrowserUntilTheScanEnds(t *testing.T) {
	fake := &fakeLogin{scan: make(chan bool, 1)}
	requestCtx, cancelRequest := context.WithCancel(context.Background())

	response, err := loginService(fake).GetLoginQrcode(requestCtx)
	if err != nil || response.IsLoggedIn || response.Img == "" {
		t.Fatalf("response = %+v, %v", response, err)
	}
	cancelRequest() // MCP 请求结束

	if fake.sessionCtx.Err() != nil {
		t.Fatalf("browser context ended with the request: %v", fake.sessionCtx.Err())
	}
	if fake.fetchCtx.Err() == nil {
		t.Error("the fetch context is still live after returning")
	}
	deadline, ok := fake.sessionCtx.Deadline()
	if !ok || time.Until(deadline) > 4*time.Minute || time.Until(deadline) < 3*time.Minute {
		t.Errorf("session deadline = %v %v", deadline, ok)
	}
	if left, err := time.ParseDuration(response.Timeout); err != nil || left > 4*time.Minute || left < 3*time.Minute {
		t.Errorf("reported timeout = %q", response.Timeout)
	}
	if _, closed := fake.counts(); closed != 0 {
		t.Fatal("browser closed before the scan")
	}
	fake.scan <- true
	eventually(t, "cookies saved and browser closed", func() bool {
		saved, closed := fake.counts()
		return saved == 1 && closed == 1
	})
	eventually(t, "session context released", func() bool { return fake.sessionCtx.Err() != nil })
}

func TestGetLoginQrcodeClosesTheBrowserWhenNothingIsPending(t *testing.T) {
	for name, fake := range map[string]*fakeLogin{
		"already logged in": {loggedIn: true},
		"fetch failed":      {fetchErr: errors.New("no qrcode")},
	} {
		t.Run(name, func(t *testing.T) {
			_, _ = loginService(fake).GetLoginQrcode(context.Background())
			if saved, closed := fake.counts(); saved != 0 || closed != 1 {
				t.Errorf("saved %d closed %d", saved, closed)
			}
			if fake.sessionCtx.Err() == nil {
				t.Error("session context left running")
			}
		})
	}
}

// 调用方取消时，取码要跟着停。
func TestGetLoginQrcodeFetchFollowsTheCaller(t *testing.T) {
	requestCtx, cancel := context.WithCancel(context.Background())
	fake := &fakeLogin{scan: make(chan bool, 1)}
	service := &XiaohongshuService{openLogin: func(ctx context.Context) (loginSession, error) {
		fake.sessionCtx = ctx
		return &cancelWhileFetching{fakeLogin: fake, cancel: cancel}, nil
	}}
	if _, err := service.GetLoginQrcode(requestCtx); err == nil {
		t.Fatal("fetch ignored the caller's cancellation")
	}
	if _, closed := fake.counts(); closed != 1 {
		t.Errorf("closed = %d", closed)
	}
}

type cancelWhileFetching struct {
	*fakeLogin
	cancel context.CancelFunc
}

func (c *cancelWhileFetching) fetchQrcode(ctx context.Context) (string, bool, error) {
	c.cancel()
	select {
	case <-ctx.Done():
		return "", false, ctx.Err()
	case <-time.After(2 * time.Second):
		return "img", false, nil
	}
}
