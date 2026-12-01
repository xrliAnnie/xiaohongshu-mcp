//go:build windows

package browser

// 管道浏览器靠进程组和继承的 fd 3/4，Windows 上不支持：能编译，启动浏览器时报错。

import (
	"context"
	"errors"
	"os/exec"
)

var errPipeUnsupported = errors.New("browser over --remote-debugging-pipe is not supported on Windows")

type pipeProcess struct {
	transport *pipeTransport
}

func startPipeProcess(context.Context, *exec.Cmd) (*pipeProcess, error) {
	return nil, errPipeUnsupported
}

func (p *pipeProcess) Close() error { return nil }
