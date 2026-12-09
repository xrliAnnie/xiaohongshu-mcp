//go:build !windows

package browser

// 浏览器进程和两根管道的持有者。寿命跟着调用方的 context：
// context 结束就杀整个进程组、关管道，卡住的 CDP 调用随之返回。

import (
	"context"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

type pipeProcess struct {
	transport  *pipeTransport
	command    *exec.Cmd
	pid        int
	stop, done chan struct{}
	stopOnce   sync.Once
	cleanupErr error
}

// 接管 Start 后的 cmd。组长在整组被杀之前不回收：未回收的组长占住 PID/PGID，
// 迟到的清理不会误杀复用了同一编号的无关进程组。
func startPipeProcess(ctx context.Context, cmd *exec.Cmd) (*pipeProcess, error) {
	if ctx.Err() != nil || cmd == nil || cmd.Process != nil || len(cmd.ExtraFiles) != 0 || cmd.SysProcAttr != nil {
		return nil, errCDPPipe
	}
	commandsR, commandsW, err := os.Pipe()
	if err != nil {
		return nil, errCDPPipe
	}
	responsesR, responsesW, err := os.Pipe()
	if err != nil {
		_ = commandsR.Close()
		_ = commandsW.Close()
		return nil, errCDPPipe
	}
	// Stdin/Stdout/Stderr 留空即接到 /dev/null。
	cmd.ExtraFiles = []*os.File{commandsR, responsesW} // fd 3、fd 4
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = cmd.Start()
	_ = commandsR.Close()
	_ = responsesW.Close()
	if err != nil {
		_ = commandsW.Close()
		_ = responsesR.Close()
		return nil, errCDPPipe
	}
	p := &pipeProcess{
		transport: newPipeTransport(responsesR, commandsW), command: cmd, pid: cmd.Process.Pid,
		stop: make(chan struct{}), done: make(chan struct{}),
	}
	p.transport.onClose = p.requestStop
	go func() {
		select {
		case <-ctx.Done():
			p.requestStop()
		case <-p.done:
		}
	}()
	go func() {
		defer close(p.done)
		<-p.stop
		if err := syscall.Kill(-p.pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
			p.cleanupErr = errCDPPipe
		}
		_ = p.transport.Close()
		// 只在这里 Wait 一次，且在整组收到信号之后。
		_ = cmd.Wait()
	}()
	return p, nil
}

func (p *pipeProcess) requestStop() { p.stopOnce.Do(func() { close(p.stop) }) }

func (p *pipeProcess) Close() error {
	p.requestStop()
	select {
	case <-p.done:
		return p.cleanupErr
	case <-time.After(5 * time.Second):
		return errCDPPipe
	}
}
