//go:build !windows

package browser

// 管道进程：fd 3/4 交接、整组杀、调用方 context 结束即停；不起真 Chromium。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func eventuallyGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("pid %d still exists", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// 子进程助手：只用继承来的匿名管道。
func TestPipeProcessHelper(t *testing.T) {
	if os.Getenv("XHS_TEST_PIPE_HELPER") != "1" {
		return
	}
	peer := newPipeTransport(os.NewFile(3, "commands"), os.NewFile(4, "responses"))
	data, err := peer.Read()
	if err != nil {
		os.Exit(2)
	}
	var request struct {
		ID int `json:"id"`
	}
	if json.Unmarshal(data, &request) != nil {
		os.Exit(3)
	}
	descendant := exec.Command("/bin/sleep", "30")
	if descendant.Start() != nil {
		os.Exit(4)
	}
	response := []byte(fmt.Sprintf(`{"id":%d,"result":{"pid":%d,"child":%d}}`, request.ID, os.Getpid(), descendant.Process.Pid))
	if peer.Send(response) != nil {
		os.Exit(5)
	}
	for {
		time.Sleep(time.Second)
	}
}

func helperCommand() *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestPipeProcessHelper$")
	cmd.Env = []string{"XHS_TEST_PIPE_HELPER=1", "PATH=/usr/bin:/bin"}
	return cmd
}

func TestPipeProcessHandsOffFDsAndClosesTheWholeGroup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	process, err := startPipeProcess(ctx, helperCommand())
	if err != nil {
		t.Fatal(err)
	}
	defer process.Close()
	if err := process.transport.Send([]byte(`{"id":1}`)); err != nil {
		t.Fatal(err)
	}
	response, err := process.transport.Read()
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Result struct {
			PID   int `json:"pid"`
			Child int `json:"child"`
		} `json:"result"`
	}
	if json.Unmarshal(response, &result) != nil || result.Result.PID != process.pid || result.Result.Child <= 0 {
		t.Fatalf("response = %s", response)
	}
	if err := process.Close(); err != nil {
		t.Fatal(err)
	}
	eventuallyGone(t, result.Result.PID)
	eventuallyGone(t, result.Result.Child)
}

func TestPipeProcessEndsWithTheCallerContext(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	cmd := exec.Command("/bin/sleep", "30")
	if _, err := startPipeProcess(cancelled, cmd); err == nil || cmd.Process != nil {
		t.Fatal("started after cancellation")
	}
	if _, err := startPipeProcess(context.Background(), exec.Command("/nonexistent/xhs-browser")); err == nil {
		t.Fatal("accepted a failed start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	process, err := startPipeProcess(ctx, helperCommand())
	if err != nil {
		t.Fatal(err)
	}
	defer process.Close()
	readDone := make(chan error, 1)
	go func() { _, err := process.transport.Read(); readDone <- err }()
	select {
	case err := <-readDone:
		if err == nil {
			t.Fatal("read succeeded without a request")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("read stayed blocked after the context ended")
	}
	eventuallyGone(t, process.pid)
}
