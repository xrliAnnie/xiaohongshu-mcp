package browser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/proto"
	"github.com/stretchr/testify/require"
)

type closingCDP struct {
	called chan struct{}
	err    error
}

func (c closingCDP) Call(ctx context.Context, _, method string, _ any) ([]byte, error) {
	if method != (proto.BrowserClose{}).ProtoReq() {
		return nil, errors.New("unexpected CDP command")
	}
	close(c.called)
	if c.err != nil {
		return nil, c.err
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (c closingCDP) Event() <-chan *cdp.Event { return nil }

func TestSearchBrowserCloseJoinsOwnedExit(t *testing.T) {
	for _, stuck := range []bool{true, false} {
		name := "close error"
		if stuck {
			name = "close waits for deadline"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			client := closingCDP{called: make(chan struct{})}
			if !stuck {
				client.err = errors.New("fixture close failure")
			}
			interrupted := make(chan struct{})
			watchDone := make(chan struct{})
			close(watchDone)
			var stop sync.Once
			owner := &SearchBrowser{
				browser: rod.New().Client(client), profile: t.TempDir(),
				exited: make(chan struct{}), watchDone: watchDone,
				cancel: func() { stop.Do(func() { close(interrupted) }) },
			}
			done := make(chan error, 1)
			go func() { done <- owner.Close(ctx, func() {}) }()
			select {
			case <-client.called:
			case <-time.After(5 * time.Second):
				t.Fatal("close did not reach browser")
			}
			if stuck {
				cancel()
			}
			select {
			case <-interrupted:
			case <-time.After(5 * time.Second):
				t.Fatal("owned process was not interrupted")
			}
			select {
			case err := <-done:
				t.Fatalf("returned before process exit: %v", err)
			default:
			}
			close(owner.exited)
			select {
			case err := <-done:
				if stuck {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.ErrorIs(t, err, client.err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("did not release after process exit")
			}
			require.NoDirExists(t, owner.profile)
		})
	}
}

// 报错尾部只留「级别:源文件名(行号)」：消息正文、目录、INFO/WARNING、残缺行都不能进日志。
func TestChromiumErrorsKeepsOnlyLevelAndSourceLine(t *testing.T) {
	var log strings.Builder
	log.WriteString("85.000001:ERROR:cut_line.cc(1)] 哨兵正文\n")
	log.WriteString("[1:2:1222/010203.000001:INFO:info.cc(1)] 哨兵正文\n")
	log.WriteString("[1:2:1222/010203.000002:WARNING:warn.cc(2)] https://example.test/search_result?keyword=哨兵搜索词\n")
	for i := 1; i <= 9; i++ {
		fmt.Fprintf(&log, "[1:2:1222/010203.%06d:ERROR:/Users/哨兵目录/src/render_%d.cc(%d)] 哨兵正文 https://example.test/?keyword=哨兵搜索词 /Users/哨兵路径\n", i, i, i*10)
	}
	log.WriteString("[1:2:1222/010203.000010:FATAL:gpu.cc(7)] 哨兵正文\n")
	log.WriteString("[1:2:1222/010203.000011:ERROR:/Users/哨兵目录/哨兵搜索词(3)] 不是源文件\n")
	log.WriteString("[1:2:1222/010203.000012:ERROR:half.cc(")

	require.Equal(t, "ERROR:render_3.cc(30),ERROR:render_4.cc(40),ERROR:render_5.cc(50),ERROR:render_6.cc(60),"+
		"ERROR:render_7.cc(70),ERROR:render_8.cc(80),ERROR:render_9.cc(90),FATAL:gpu.cc(7)", chromiumErrors([]byte(log.String())))
	require.Equal(t, "none", chromiumErrors([]byte("[1:2:1222/010203.000001:INFO:info.cc(1)] x\n")))
	require.Equal(t, "none", chromiumErrors(nil))
}

// 报错文件只用来记日志：建不出来时浏览器照常启动。
func TestSearchBrowserStartsWithoutErrorLogFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("COOKIES_PATH", filepath.Join(dir, "missing.json"))
	t.Setenv("XHS_PROXY", "")
	old := chromiumLogName
	chromiumLogName = "no-such-dir/chromium-stderr.log"
	t.Cleanup(func() { chromiumLogName = old })
	started := filepath.Join(dir, "started")
	bin := filepath.Join(dir, "fixture-browser")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\n: > '"+started+"'\nexit 1\n"), 0700))

	_, err := NewSearchBrowser(context.Background(), true, time.Second, WithBinPath(bin))
	require.FileExists(t, started)
	require.ErrorContains(t, err, "浏览器在调试端口就绪前退出")
	require.ErrorContains(t, err, "chromium_errors=unreadable")
}
