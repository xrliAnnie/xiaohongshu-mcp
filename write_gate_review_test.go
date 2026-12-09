package main

// FLY-6437 代码评审第 1、2 轮（R1-3、R1-4、R1-6、R1-8、R2-1）。

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// R1-3：媒体复制期间窗口关了或到期，这次写还没开始执行，不能执行。
func TestWriteGateWindowGoneWhilePreparingDoesNotExecute(t *testing.T) {
	for name, end := range map[string]func(*rig){
		"closed":  func(r *rig) { r.closeRequest(`{"initiator":"Raya"}`) },
		"expired": func(r *rig) { r.clock.Advance(61 * time.Minute) },
	} {
		t.Run(name, func(t *testing.T) {
			hooked := &hookedMedia{}
			r := newRig(t, rigOptions{wrapMedia: func(inner mediaStager) mediaStager {
				hooked.mediaStager = inner
				return hooked
			}})
			r.openWindow("")
			session := r.client(testContext(t))
			video, _ := r.inboxFile("clip.mp4", "video-bytes")
			hooked.after = func() { end(r) }

			reply := r.call(session, "publish_with_video", map[string]any{"title": "t", "content": "c", "video": video})

			if !reply.IsError || !strings.Contains(reply.Text, "没有执行") {
				t.Errorf("reply = %+v", reply)
			}
			if got := len(r.writes.calls()); got != 0 {
				t.Errorf("writes executed = %d", got)
			}
			for _, message := range r.bridge.messages() {
				if strings.Contains(message, "发视频") {
					t.Errorf("refused write was recorded: %q", message)
				}
			}
			if entries, err := os.ReadDir(r.home + "/media"); err != nil || len(entries) != 0 {
				t.Errorf("private copies left: %v %v", entries, err)
			}
		})
	}
}

// R1-4：ID 原样拼进浏览器地址和页面选择器；推送和记录显示的目标必须就是执行的目标。
func TestWriteGateRefusesIDsThatWouldChangeTheTarget(t *testing.T) {
	bad := []struct {
		name string
		args map[string]any
	}{
		{"post_comment_to_feed", map[string]any{"feed_id": testFeedID + "/../../user/profile/other", "xsec_token": "t", "content": "x"}},
		{"like_feed", map[string]any{"feed_id": testFeedID + "?next=1", "xsec_token": "t"}},
		{"favorite_feed", map[string]any{"feed_id": testFeedID + "#frag", "xsec_token": "t"}},
		{"like_feed", map[string]any{"feed_id": "..", "xsec_token": "t", "unlike": true}},
		{"reply_comment_in_feed", map[string]any{"feed_id": testFeedID, "xsec_token": "t", "comment_id": "c1, .comment-item", "content": "x"}},
		{"reply_comment_in_feed", map[string]any{"feed_id": testFeedID, "xsec_token": "t", "user_id": `u"] , [data-user-id="v`, "content": "x"}},
	}
	for _, perAction := range []bool{false, true} {
		r := newRig(t, rigOptions{perAction: perAction})
		if !perAction {
			r.openWindow("")
		}
		session := r.client(testContext(t))
		pushes, records := r.duo.count("/auth/v2/auth"), len(r.bridge.messages())
		for _, tc := range bad {
			reply := r.call(session, tc.name, tc.args)
			if !reply.IsError || !strings.Contains(reply.Text, "ID 只能是") {
				t.Errorf("perAction=%v %s %v: reply = %+v", perAction, tc.name, tc.args, reply)
			}
		}
		if len(r.writes.calls()) != 0 || r.duo.count("/auth/v2/auth") != pushes || len(r.bridge.messages()) != records {
			t.Errorf("perAction=%v: writes %d, pushes %d, records %v", perAction, len(r.writes.calls()), r.duo.count("/auth/v2/auth")-pushes, r.bridge.messages()[records:])
		}
	}
}

// R1-6：推送过期之后才处理到的批准不算数（例如读到回包后机器睡过去了）。
func TestWriteGateIgnoresAnApprovalHandledAfterPushEndBy(t *testing.T) {
	t.Run("window", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		r.openRequest("")
		r.duo.waitPush()
		eventually(t, "status request", func() bool { return r.duo.count("/auth/v2/auth_status") == 1 })
		r.clock.Advance(81 * time.Second)
		r.duo.approve()
		r.waitIdle()
		if got := r.status(); got.State != "closed" || got.CooldownUntil == nil {
			t.Fatalf("status = %+v", got)
		}
		for _, message := range r.bridge.messages() {
			t.Errorf("late approval produced record %q", message)
		}
	})
	t.Run("per action", func(t *testing.T) {
		r := newRig(t, rigOptions{perAction: true})
		session := r.client(testContext(t))
		done := r.callAsync(session, "post_comment_to_feed", comment("太晚"))
		r.duo.waitPush()
		eventually(t, "status request", func() bool { return r.duo.count("/auth/v2/auth_status") == 1 })
		r.clock.Advance(81 * time.Second)
		r.duo.approve()
		if reply := waitReply(t, done); !reply.IsError || len(r.writes.calls()) != 0 {
			t.Errorf("reply = %+v, writes %d", reply, len(r.writes.calls()))
		}
	})
}

// R1-7：发推送前写的状态要落到盘上：改名之后同步父目录；同步失败就不推。
func TestWriteGateSyncsTheDirectoryAfterTheStateRename(t *testing.T) {
	real := syncDirectory
	t.Cleanup(func() { syncDirectory = real })

	t.Run("after the rename", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		seen := make(chan string, 8)
		syncDirectory = func(dir string) error {
			data, _ := os.ReadFile(r.statePath)
			seen <- dir + " " + string(data)
			return real(dir)
		}
		r.openAndWaitPush("open")
		got := <-seen
		if !strings.HasPrefix(got, r.home+" ") || !strings.Contains(got, `"noPushUntil":"2`) {
			t.Errorf("directory sync saw %q", got)
		}
	})

	t.Run("sync failure means no push", func(t *testing.T) {
		syncDirectory = func(string) error { return os.ErrInvalid }
		r := newRig(t, rigOptions{})
		r.openRequest("")
		r.waitIdle()
		if got := r.duo.count("/auth/v2/auth"); got != 0 {
			t.Errorf("pushes = %d", got)
		}
	})
}

// R1-8：计划外的拒绝条件不能存在。
func TestWriteGateHasNoUnplannedRefusals(t *testing.T) {
	t.Run("unreadable state file does not block", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		if err := os.WriteFile(r.statePath, []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		r.restart()
		r.openAndWaitPush("open with an unreadable state file")
	})
	t.Run("a padded close body still closes", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		r.openWindow("")
		reply := r.closeRequest(`{"initiator":"Raya"` + strings.Repeat(" ", 8192) + `}`)
		if reply.Status != http.StatusOK || reply.State != "closed" {
			t.Fatalf("close = %+v", reply)
		}
	})
	t.Run("a large Duo reply is accepted", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"stat":"OK","response":{"result":"waiting","status_msg":"`+strings.Repeat("x", 100_000)+`"}}`)
		}))
		t.Cleanup(server.Close)
		ctx := testContext(t)
		if decision, err := duoTestClient(server).Status(ctx, "tx-1"); err != nil || decision != duoWaiting {
			t.Fatalf("decision %v err %v", decision, err)
		}
	})
}

// R2-1：开关窗接口和两个 MCP 入口用同一个请求体上限（go-sdk 默认值），超了回 413。
func TestWriteWindowRoutesShareTheMCPBodyLimit(t *testing.T) {
	r := newRig(t, rigOptions{})
	// 正好 size 字节的合法请求体。
	body := func(size int) string {
		const open, end = `{"initiator":"Raya"`, `}`
		return open + strings.Repeat(" ", size-len(open)-len(end)) + end
	}
	over := body(mcp.DefaultMaxRequestBodyBytes + 1)
	for _, path := range []string{"/write-window/open", "/write-window/close"} {
		if reply := r.window(http.MethodPost, path, over); reply.Status != http.StatusRequestEntityTooLarge {
			t.Errorf("%s: status = %d (%s)", path, reply.Status, reply.Error)
		}
	}
	if reply := r.status(); reply.State != "closed" || reply.PendingID != nil {
		t.Errorf("an oversized body changed the window: %+v", reply)
	}
	if reply := r.closeRequest(body(mcp.DefaultMaxRequestBodyBytes)); reply.Status != http.StatusOK {
		t.Errorf("a body at the limit: status = %d (%s)", reply.Status, reply.Error)
	}
}
