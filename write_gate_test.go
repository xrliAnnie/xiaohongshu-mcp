package main

// FLY-6437 §4.2 / §4.3：写窗口、待批名额、状态文件、窗口接口。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/xpzouying/xiaohongshu-mcp/xiaohongshu"
)

const expectedActions = "发帖、发视频、评论、回复评论、点赞、取消点赞、收藏、取消收藏、退出登录（删除登录 cookie，之后要重新扫码）"

// 7 个写工具各一组齐全的参数。
func everyWriteCall(r *rig) []struct {
	name string
	args map[string]any
} {
	video, _ := r.inboxFile("clip.mp4", "video-bytes")
	return []struct {
		name string
		args map[string]any
	}{
		{"publish_content", map[string]any{"title": "标题", "content": "正文", "images": []any{"https://example.invalid/a.jpg"}}},
		{"publish_with_video", map[string]any{"title": "标题", "content": "正文", "video": video}},
		{"post_comment_to_feed", map[string]any{"feed_id": testFeedID, "xsec_token": testXsecToken, "content": "评论"}},
		{"reply_comment_in_feed", map[string]any{"feed_id": testFeedID, "xsec_token": testXsecToken, "comment_id": "c1", "content": "回复"}},
		{"like_feed", map[string]any{"feed_id": testFeedID, "xsec_token": testXsecToken}},
		{"favorite_feed", map[string]any{"feed_id": testFeedID, "xsec_token": testXsecToken}},
		{"delete_cookies", map[string]any{}},
	}
}

func comment(text string) map[string]any {
	return map[string]any{"feed_id": testFeedID, "xsec_token": testXsecToken, "content": text}
}

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// T1
func TestWriteGateClosedWindowRefusesEveryWriteWithoutPush(t *testing.T) {
	r := newRig(t, rigOptions{})
	session := r.client(testContext(t))

	for _, tc := range everyWriteCall(r) {
		reply := r.call(session, tc.name, tc.args)
		if !reply.IsError || !strings.Contains(reply.Text, "写窗口没开") || !strings.Contains(reply.Text, "没有发推送") {
			t.Errorf("%s: reply = %+v", tc.name, reply)
		}
	}
	if got := r.duo.requests(); got != 0 {
		t.Errorf("duo requests = %d, want 0", got)
	}
	if got := r.writes.calls(); len(got) != 0 {
		t.Errorf("writes executed = %d, want 0", len(got))
	}
	if got := r.bridge.messages(); len(got) != 0 {
		t.Errorf("Bridge messages = %v, want none", got)
	}
}

// T2
func TestWriteGateOpensOnlyAfterDuoApproval(t *testing.T) {
	r := newRig(t, rigOptions{})

	reply := r.openRequest(`{"minutes":60,"initiator":"Raya"}`)
	if reply.Status != http.StatusAccepted || reply.State != "pending" || reply.PendingID == nil || !regexp.MustCompile(`^[0-9a-f]{8}$`).MatchString(*reply.PendingID) {
		t.Fatalf("open reply = %+v", reply)
	}
	push := r.duo.waitPush()
	if push.Type != "打开小红书写窗口 60 分钟" {
		t.Errorf("push type = %q", push.Type)
	}
	keys, values := push.fields(t)
	want := []string{"时长", "期间可做", "谁能用", "发起（自报）", "单号", "请求"}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Errorf("pushinfo keys = %v, want %v", keys, want)
	}
	for key, value := range map[string]string{
		"时长": "60 分钟", "期间可做": expectedActions, "谁能用": "本机任何程序", "发起（自报）": "Raya", "单号": testIssue, "请求": *reply.PendingID,
	} {
		if values[key] != value {
			t.Errorf("pushinfo %s = %q, want %q", key, values[key], value)
		}
	}
	if state := r.status().State; state != "pending" {
		t.Fatalf("state before approval = %s", state)
	}

	r.clock.Advance(20 * time.Second)
	approvedAt := r.clock.Now()
	r.duo.approve()
	open := r.waitState("open")

	wantExpiry := approvedAt.Add(60 * time.Minute).Local().Format(time.RFC3339)
	if open.ExpiresAt == nil || *open.ExpiresAt != wantExpiry || open.Minutes == nil || *open.Minutes != 60 || open.Initiator == nil || *open.Initiator != "Raya" {
		t.Errorf("open window = %+v, want expiresAt %s", open, wantExpiry)
	}
	eventually(t, "opened record", func() bool { return len(r.bridge.messages()) == 1 })
	wantRecord := "写窗口 " + *reply.PendingID + " 已打开 60 分钟（到 " + approvedAt.Add(time.Hour).Local().Format("15:04") + "）· 发起（自报）：Raya"
	if got := r.bridge.messages()[0]; got != wantRecord {
		t.Errorf("record = %q, want %q", got, wantRecord)
	}
	if again := r.openRequest(`{}`); again.Status != http.StatusConflict || again.ExpiresAt == nil || *again.ExpiresAt != wantExpiry {
		t.Errorf("open while open = %+v", again)
	}
	if got := r.duo.count("/auth/v2/auth"); got != 1 {
		t.Errorf("pushes = %d, want 1", got)
	}
}

func TestWriteGateDefaultsInitiatorAndMinutes(t *testing.T) {
	r := newRig(t, rigOptions{})
	push := r.openWindow("")
	_, values := push.fields(t)
	if push.Type != "打开小红书写窗口 60 分钟" || values["发起（自报）"] != "未说明" {
		t.Errorf("push = %q %v", push.Type, values)
	}
}

// T3
func TestWriteGateRecordsEveryAdmittedWrite(t *testing.T) {
	r := newRig(t, rigOptions{})
	push := r.openWindow(`{"initiator":"Raya"}`)
	_, fields := push.fields(t)
	session := r.client(testContext(t))
	r.clock.Advance(23 * time.Minute)

	long := "第一行\n第二行" + strings.Repeat("长", 60)
	reply := r.call(session, "post_comment_to_feed", comment(long))
	if reply.IsError || !strings.Contains(reply.Text, "评论发表成功") {
		t.Fatalf("reply = %+v", reply)
	}
	calls := r.writes.calls()
	if len(calls) != 1 || calls[0].Content != long || calls[0].FeedID != testFeedID || calls[0].XsecToken != testXsecToken {
		t.Fatalf("calls = %+v", calls)
	}
	records := r.bridge.messages()[1:]
	if len(records) != 1 {
		t.Fatalf("records = %v", records)
	}
	short := string([]rune("第一行 第二行" + strings.Repeat("长", 60))[:40]) + "…"
	want := "评论 · " + r.clock.Now().Local().Format("01-02 15:04") +
		" · 笔记 https://www.xiaohongshu.com/explore/" + testFeedID +
		" · 「" + short + "」 · 服务返回：成功 · 写窗口 " + fields["请求"] + " 还剩 37 分钟（对 Ariel 说「关小红书写窗口」可提前关）"
	if records[0] != want {
		t.Errorf("record = %q\nwant     %q", records[0], want)
	}
	if strings.Contains(records[0], testXsecToken) {
		t.Error("record carries the xsec token")
	}
	r.bridge.mu.Lock()
	defer r.bridge.mu.Unlock()
	if len(r.bridge.issues) != 2 || r.bridge.issues[0] != testIssue || r.bridge.issues[1] != testIssue {
		t.Errorf("record destinations = %v", r.bridge.issues)
	}
}

func TestWriteGateRecordTextPerAction(t *testing.T) {
	r := newRig(t, rigOptions{})
	r.openWindow("")
	session := r.client(testContext(t))
	image, _ := r.inboxFile("a.jpg", "img")
	video, _ := r.inboxFile("b.mp4", "vid")

	for _, tc := range []struct {
		name  string
		args  map[string]any
		parts []string
	}{
		{"publish_content", map[string]any{"title": "新帖", "content": "正文", "images": []any{image, "https://example.invalid/b.jpg"}},
			[]string{"发帖 · ", "标题「新帖」", "图片 2 张", "公开可见", "服务返回：成功（发布成功，链接未取到：发布回包没有有效的笔记 ID；以主页为准，请勿重发）"}},
		{"publish_with_video", map[string]any{"title": "视频", "content": "正文", "video": video, "visibility": "仅自己可见"},
			[]string{"发视频 · ", "标题「视频」", "视频 1 个", "仅自己可见", "服务返回：成功（发布成功，链接未取到：发布回包没有有效的笔记 ID；以主页为准，请勿重发）"}},
		{"reply_comment_in_feed", map[string]any{"feed_id": testFeedID, "xsec_token": testXsecToken, "user_id": "u9", "content": "回你"},
			[]string{"回复评论 · ", "回复用户 u9 的评论", "「回你」", "服务返回：成功"}},
		{"like_feed", map[string]any{"feed_id": testFeedID, "xsec_token": testXsecToken},
			[]string{"点赞 · ", "服务返回：成功（本来就是已赞时不会改变）"}},
		{"like_feed", map[string]any{"feed_id": testFeedID, "xsec_token": testXsecToken, "unlike": true},
			[]string{"取消点赞 · ", "服务返回：成功（本来就没赞时不会改变）"}},
		{"favorite_feed", map[string]any{"feed_id": testFeedID, "xsec_token": testXsecToken},
			[]string{"收藏 · ", "服务返回：成功（本来就是已收藏时不会改变）"}},
		{"favorite_feed", map[string]any{"feed_id": testFeedID, "xsec_token": testXsecToken, "unfavorite": true},
			[]string{"取消收藏 · ", "服务返回：成功（本来就没收藏时不会改变）"}},
		{"delete_cookies", map[string]any{}, []string{"退出登录 · ", "服务返回：成功"}},
	} {
		before := len(r.bridge.messages())
		if reply := r.call(session, tc.name, tc.args); reply.IsError {
			t.Errorf("%s: %+v", tc.name, reply)
		}
		records := r.bridge.messages()[before:]
		if len(records) != 1 {
			t.Errorf("%s: records = %v", tc.name, records)
			continue
		}
		for _, part := range tc.parts {
			if !strings.Contains(records[0], part) {
				t.Errorf("%s: record %q lacks %q", tc.name, records[0], part)
			}
		}
	}
	ops := []string{}
	for _, call := range r.writes.calls() {
		ops = append(ops, call.Op)
	}
	want := "publish_content,publish_with_video,reply_comment_in_feed,like,unlike,favorite,unfavorite,delete_cookies"
	if strings.Join(ops, ",") != want {
		t.Errorf("executed = %v", ops)
	}
}

func TestPublishIssueRecordLinkFLY7338(t *testing.T) {
	for _, tc := range []struct {
		name, tool, postID   string
		perAction, scheduled bool
		executorErr          error
	}{
		{"image", "publish_content", "64f1a2b3c4d5e6f7a8b9c0d1", false, false, nil},
		{"video", "publish_with_video", "64f1a2b3c4d5e6f7a8b9c0d2", true, false, nil},
		{"scheduled with no ID", "publish_with_video", "", false, true, nil},
		{"success without ID", "publish_content", "", false, false, nil},
		{"executor error", "publish_content", "", false, false, errors.New("fixture publish failed")},
		{"image HTTP rejection", "publish_content", "", false, false, fmt.Errorf("发布失败: %w", xiaohongshu.ErrPublishRejected)},
		{"video HTTP rejection", "publish_with_video", "", true, false, fmt.Errorf("发布失败: %w", xiaohongshu.ErrPublishRejected)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, rigOptions{perAction: tc.perAction})
			if !tc.perAction {
				r.openWindow("")
			}
			r.writes.set(func() {
				r.writes.postID = tc.postID
				r.writes.err = tc.executorErr
			})
			file, _ := r.inboxFile("media.bin", "media")
			args := map[string]any{"title": "本次发布", "content": "正文"}
			if tc.tool == "publish_content" {
				args["images"] = []any{file}
			} else {
				args["video"] = file
			}
			if tc.scheduled {
				args["schedule_at"] = "2027-01-02T03:04:05+08:00"
			}
			before := len(r.bridge.messages())
			session := r.client(testContext(t))
			var reply toolReply
			if tc.perAction {
				done := r.callAsync(session, tc.tool, args)
				r.duo.waitPush()
				r.duo.approve()
				reply = waitReply(t, done)
			} else {
				reply = r.call(session, tc.tool, args)
			}
			records := r.bridge.messages()[before:]
			if len(records) != 1 || len(r.writes.calls()) != 1 || reply.IsError != (tc.executorErr != nil) {
				t.Fatalf("want one publish and one record, reply=%+v records=%v", reply, records)
			}
			record := records[0]
			if !strings.Contains(record, "标题「本次发布」") || !strings.Contains(record, r.clock.Now().Local().Format("01-02 15:04")) {
				t.Errorf("missing action details: %s", record)
			}
			switch {
			case errors.Is(tc.executorErr, xiaohongshu.ErrPublishRejected):
				const rejection = "平台回包明确拒绝本次发布（以主页为准，确认没发出再重试）"
				if !strings.Contains(reply.Text, rejection) || !strings.Contains(record, "服务报错："+rejection) ||
					strings.Contains(reply.Text, "发布成功") || strings.Contains(record, "发布成功") {
					t.Errorf("rejection misreported: reply=%+v record=%s", reply, record)
				}
			case tc.executorErr != nil:
				if strings.Contains(record, "链接未取到") || !strings.Contains(record, "服务报错") {
					t.Errorf("failure misreported: %s", record)
				}
			case tc.postID != "":
				if !strings.Contains(reply.Text, tc.postID) || !strings.Contains(record, "https://www.xiaohongshu.com/explore/"+tc.postID) {
					t.Errorf("result or record has no link for new note: reply=%+v record=%s", reply, record)
				}
			default:
				if !strings.Contains(record, "发布成功，链接未取到") || !strings.Contains(record, "回包") {
					t.Errorf("missing-link result absent: %s", record)
				}
				if tc.scheduled && !strings.Contains(record, "定时 2027-01-02T03:04:05+08:00") {
					t.Errorf("schedule lost: %s", record)
				}
			}
			if tc.perAction && !strings.Contains(record, "逐条批准 ") || !tc.perAction && !strings.Contains(record, "写窗口 ") {
				t.Errorf("missing approval attribution: %s", record)
			}
		})
	}
}

func TestWriteGateRecordsErrorsAndPanics(t *testing.T) {
	r := newRig(t, rigOptions{})
	r.openWindow("")
	session := r.client(testContext(t))

	r.writes.set(func() { r.writes.err = errors.New("页面上找不到按钮 xsec_token=" + testXsecToken) })
	if reply := r.call(session, "post_comment_to_feed", comment("甲")); !reply.IsError {
		t.Errorf("reply = %+v", reply)
	}
	failed := r.bridge.messages()[len(r.bridge.messages())-1]
	if !strings.Contains(failed, "服务报错：") || !strings.Contains(failed, "（可能没发出去，也可能已发出，去主页看）") || strings.Contains(failed, testXsecToken) {
		t.Errorf("error record = %q", failed)
	}

	r.writes.set(func() { r.writes.err = context.DeadlineExceeded })
	r.call(session, "like_feed", map[string]any{"feed_id": testFeedID, "xsec_token": testXsecToken})
	if got := r.bridge.messages()[len(r.bridge.messages())-1]; !strings.Contains(got, "服务报错：超时") {
		t.Errorf("timeout record = %q", got)
	}

	r.writes.set(func() { r.writes.err, r.writes.panicWith = nil, "boom" })
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"post_comment_to_feed", comment("乙")},
		{"reply_comment_in_feed", map[string]any{"feed_id": testFeedID, "xsec_token": testXsecToken, "comment_id": "c1", "content": "丙"}},
	} {
		before := len(r.bridge.messages())
		reply := r.call(session, tc.name, tc.args)
		// 记录发完后 panic 原样抛给外层 withPanicRecovery。
		if !reply.IsError || !strings.Contains(reply.Text, "内部错误") {
			t.Errorf("%s: reply = %+v", tc.name, reply)
		}
		records := r.bridge.messages()[before:]
		if len(records) != 1 || !strings.Contains(records[0], "服务报错：内部错误") {
			t.Errorf("%s: records = %v", tc.name, records)
		}
	}
}

func TestWriteGateRecordFailureDoesNotBlockTheWrite(t *testing.T) {
	r := newRig(t, rigOptions{recordTimeout: 200 * time.Millisecond})
	r.openWindow("")
	session := r.client(testContext(t))

	r.bridge.configure(func() { r.bridge.status, r.bridge.code = http.StatusBadGateway, "discord_failed" })
	reply := r.call(session, "post_comment_to_feed", comment("甲"))
	if reply.IsError || !strings.Contains(reply.Text, "评论发表成功") || !strings.Contains(reply.Text, "写记录没发到单串（Discord 没收下）。这次写已经执行，不要再调用写工具重发") {
		t.Errorf("500: reply = %+v", reply)
	}
	r.bridge.configure(func() { r.bridge.status, r.bridge.code = http.StatusConflict, "thread_changed" })
	if reply := r.call(session, "post_comment_to_feed", comment("换串")); reply.IsError ||
		!strings.Contains(reply.Text, "写记录没发到单串（这张单的讨论串刚换过）。这次写已经执行，不要再调用写工具重发") ||
		strings.Contains(reply.Text, "重试") {
		t.Errorf("409: reply = %+v", reply)
	}
	r.bridge.configure(func() { r.bridge.hang = true })
	reply = r.call(session, "post_comment_to_feed", comment("乙"))
	if reply.IsError || !strings.Contains(reply.Text, "写记录没发到单串（Bridge 超时）。这次写已经执行，不要再调用写工具重发") {
		t.Errorf("timeout: reply = %+v", reply)
	}
	if strings.Contains(reply.Text, testRecordToken) || strings.Contains(reply.Text, "重试") {
		t.Error("record failure leaked token or advised retry")
	}
	if got := len(r.writes.calls()); got != 3 {
		t.Errorf("writes executed = %d, want 3", got)
	}
}

// T4
func TestWriteGateExpires(t *testing.T) {
	r := newRig(t, rigOptions{})
	r.openWindow("")
	session := r.client(testContext(t))

	r.clock.Advance(60*time.Minute - time.Second)
	if reply := r.call(session, "post_comment_to_feed", comment("还在窗口里")); reply.IsError {
		t.Fatalf("inside the window: %+v", reply)
	}
	r.clock.Advance(time.Second)
	r.waitState("closed")
	eventually(t, "expiry record", func() bool {
		messages := r.bridge.messages()
		return len(messages) > 0 && strings.HasSuffix(messages[len(messages)-1], " 已关闭（到期）")
	})
	pushes := r.duo.count("/auth/v2/auth")
	if reply := r.call(session, "post_comment_to_feed", comment("过期了")); !reply.IsError || !strings.Contains(reply.Text, "写窗口没开") {
		t.Errorf("after expiry: %+v", reply)
	}
	if r.duo.count("/auth/v2/auth") != pushes || len(r.writes.calls()) != 1 {
		t.Errorf("after expiry: pushes %d, writes %d", r.duo.count("/auth/v2/auth"), len(r.writes.calls()))
	}
}

func TestWriteGateStaleTimerLeavesNewWindowAlone(t *testing.T) {
	r := newRig(t, rigOptions{})
	r.openWindow(`{"minutes":5}`)
	if reply := r.closeRequest(""); reply.State != "closed" {
		t.Fatalf("close = %+v", reply)
	}
	r.openWindow(`{"minutes":60}`)

	r.clock.Advance(6 * time.Minute) // 第一个窗口的定时器这时触发
	if state := r.status().State; state != "open" {
		t.Fatalf("new window state = %s", state)
	}
	for _, message := range r.bridge.messages() {
		if strings.Contains(message, "到期") && !strings.Contains(message, "已打开") {
			t.Errorf("unexpected expiry record %q", message)
		}
	}
}

// T5
func TestWriteGateEarlyClose(t *testing.T) {
	r := newRig(t, rigOptions{})
	r.openWindow("")
	session := r.client(testContext(t))

	reply := r.closeRequest(`{"initiator":"Raya"}`)
	if reply.Status != http.StatusOK || reply.State != "closed" || reply.Cancelled || reply.ExpiresAt != nil {
		t.Fatalf("close = %+v", reply)
	}
	messages := r.bridge.messages()
	if !strings.HasSuffix(messages[len(messages)-1], " 已提前关闭 · 发起（自报）：Raya") {
		t.Errorf("records = %v", messages)
	}
	if got := r.call(session, "post_comment_to_feed", comment("关了")); !got.IsError || !strings.Contains(got.Text, "写窗口没开") {
		t.Errorf("after close: %+v", got)
	}
	before := len(r.bridge.messages())
	if again := r.closeRequest(""); again.Status != http.StatusOK || again.State != "closed" || again.Cancelled {
		t.Errorf("close twice = %+v", again)
	}
	if len(r.bridge.messages()) != before {
		t.Error("closing a closed window sent a record")
	}
}

func TestWriteGateRunningWriteFinishesAfterClose(t *testing.T) {
	r := newRig(t, rigOptions{})
	r.openWindow("")
	session := r.client(testContext(t))
	r.writes.set(func() { r.writes.during = func() { r.closeRequest("") } })

	if reply := r.call(session, "post_comment_to_feed", comment("执行中被关")); reply.IsError {
		t.Fatalf("reply = %+v", reply)
	}
	records := r.bridge.messages()
	last := records[len(records)-1]
	if !strings.Contains(last, "服务返回：成功") || !strings.Contains(last, " 已关") {
		t.Errorf("record = %q", last)
	}
}

// T6：Duo 给了终态但没批。
func TestWriteGateDeniedPushCoolsDown(t *testing.T) {
	for _, outcome := range []duoReply{{"deny", "deny"}, {"deny", "timeout"}, {"allow", "bypass"}} {
		t.Run(outcome.result+"/"+outcome.status, func(t *testing.T) {
			r := newRig(t, rigOptions{})
			r.openRequest("")
			r.duo.waitPush()
			r.duo.reply(outcome.result, outcome.status)
			r.waitIdle()
			if state := r.status().State; state != "closed" {
				t.Fatalf("state = %s", state)
			}

			cooled := r.openRequest("")
			if cooled.Status != http.StatusTooManyRequests || cooled.CooldownUntil == nil || r.duo.count("/auth/v2/auth") != 1 {
				t.Fatalf("during cooldown: %+v, pushes %d", cooled, r.duo.count("/auth/v2/auth"))
			}
			r.clock.Advance(2*time.Minute - time.Second)
			if reply := r.openRequest(""); reply.Status != http.StatusTooManyRequests {
				t.Fatalf("one second early: %+v", reply)
			}
			r.clock.Advance(time.Second)
			if reply := r.openRequest(""); reply.Status != http.StatusAccepted {
				t.Fatalf("after cooldown: %+v", reply)
			}
			r.duo.waitPush()
			r.duo.approve()
			r.waitState("open")
		})
	}
}

// T6：/auth 发出去了但结果不明，名额占到 pushEndBy，再冷却 2 分钟。
func TestWriteGateUnknownPushHoldsTheSlot(t *testing.T) {
	for name, change := range map[string]func(*fakeDuo){
		"auth response lost": func(d *fakeDuo) { d.authDrop = true },
		"auth 429":           func(d *fakeDuo) { d.authStatus = http.StatusTooManyRequests },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, rigOptions{})
			r.duo.configure(func() { change(r.duo) })
			start := r.clock.Now()
			r.openRequest("")
			r.duo.waitPush()
			eventually(t, "hold timer", func() bool { return r.clock.hasTimerWithin(80 * time.Second) })
			if got := r.status(); got.State != "pending" {
				t.Fatalf("state = %+v", got)
			}
			r.clock.Advance(80*time.Second - time.Second - r.clock.Now().Sub(start))
			if reply := r.openRequest(""); reply.Status != http.StatusConflict {
				t.Fatalf("before pushEndBy: %+v", reply)
			}
			r.clock.Advance(time.Second)
			r.waitIdle()
			if reply := r.openRequest(""); reply.Status != http.StatusTooManyRequests {
				t.Fatalf("after pushEndBy: %+v", reply)
			}
			r.duo.configure(func() { r.duo.authDrop, r.duo.authStatus = false, http.StatusOK })
			r.clock.Advance(2 * time.Minute)
			if reply := r.openRequest(""); reply.Status != http.StatusAccepted {
				t.Fatalf("after cooldown: %+v", reply)
			}
			r.duo.waitPush()
			if got := r.duo.count("/auth/v2/auth"); got != 2 {
				t.Errorf("pushes = %d, want 2", got)
			}
		})
	}
}

func TestWriteGateNoTerminalStatusByPushEndBy(t *testing.T) {
	r := newRig(t, rigOptions{})
	r.duo.configure(func() { r.duo.alwaysWaiting = true })
	r.openRequest("")
	r.duo.waitPush()
	eventually(t, "poll timer", func() bool { return r.clock.hasTimerWithin(time.Second) })
	r.clock.Advance(100 * time.Second)
	r.waitIdle()
	if got := r.status(); got.State != "closed" || got.CooldownUntil == nil {
		t.Fatalf("after pushEndBy: %+v", got)
	}
	if reply := r.openRequest(""); reply.Status != http.StatusTooManyRequests {
		t.Fatalf("open = %+v", reply)
	}
}

// T6：auth_status 是长轮询，截止时间是 pushEndBy，不按 10 秒截断。
func TestWriteGateStatusLongPollRunsToPushEndBy(t *testing.T) {
	recorder := &deadlineRecorder{deadlines: map[string]time.Time{}}
	r := newRig(t, rigOptions{})
	recorder.next = r.duo.server.Client().Transport
	r.options.duoTransport = recorder
	r.restart()
	start := r.clock.Now()

	r.openRequest("")
	r.duo.waitPush()
	eventually(t, "status request", func() bool { return r.duo.count("/auth/v2/auth_status") == 1 })
	r.clock.Advance(30 * time.Second)
	r.duo.approve()
	r.waitState("open")

	if got, want := recorder.deadline("/auth/v2/auth"), start.Add(15*time.Second); !got.Equal(want) {
		t.Errorf("/auth deadline = %s, want sendBy %s", got, want)
	}
	if got, want := recorder.deadline("/auth/v2/auth_status"), start.Add(80*time.Second); !got.Equal(want) {
		t.Errorf("/auth_status deadline = %s, want pushEndBy %s", got, want)
	}
}

// T7
func TestWriteGatePendingBlocksAndCloseCancels(t *testing.T) {
	r := newRig(t, rigOptions{})
	first := r.openRequest("")
	r.duo.waitPush()

	if reply := r.openRequest(""); reply.Status != http.StatusConflict || r.duo.count("/auth/v2/auth") != 1 {
		t.Fatalf("open while pending: %+v", reply)
	}
	cancelled := r.closeRequest(`{"initiator":"Raya"}`)
	if cancelled.Status != http.StatusOK || cancelled.State != "closed" || !cancelled.Cancelled || cancelled.PendingID == nil || *cancelled.PendingID != *first.PendingID {
		t.Fatalf("close while pending = %+v", cancelled)
	}
	if reply := r.openRequest(""); reply.Status != http.StatusConflict {
		t.Fatalf("open after cancel, push still out: %+v", reply)
	}
	r.duo.approve()
	r.waitIdle()
	if got := r.status(); got.State != "closed" || got.CooldownUntil != nil {
		t.Fatalf("after approving the cancelled push: %+v", got)
	}
	for _, message := range r.bridge.messages() {
		t.Errorf("cancelled push produced record %q", message)
	}
	r.openAndWaitPush("open right after")
}

// T8
func TestWriteGatePreauthRefusalNeverPushes(t *testing.T) {
	device := func(id string, capabilities ...any) any {
		return map[string]any{"device": id, "capabilities": capabilities}
	}
	good := "DPABCDEFGHIJKLMNOPQR"
	for name, change := range map[string]func(*fakeDuo){
		"result deny":  func(d *fakeDuo) { d.preauthBody = map[string]any{"result": "deny"} },
		"result allow": func(d *fakeDuo) { d.preauthBody = map[string]any{"result": "allow"} },
		"other device": func(d *fakeDuo) {
			d.preauthBody = map[string]any{"result": "auth", "devices": []any{device("DPZZZZZZZZZZZZZZZZZZ", "push")}}
		},
		"device twice": func(d *fakeDuo) {
			d.preauthBody = map[string]any{"result": "auth", "devices": []any{device(good, "push"), device(good, "push")}}
		},
		"no push": func(d *fakeDuo) {
			d.preauthBody = map[string]any{"result": "auth", "devices": []any{device(good, "sms")}}
		},
		"verified push": func(d *fakeDuo) {
			d.preauthBody = map[string]any{"result": "auth", "verification_code": "123", "devices": []any{device(good, "push")}}
		},
		"preauth 500": func(d *fakeDuo) { d.preauthStatus = http.StatusInternalServerError },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, rigOptions{})
			r.duo.configure(func() { change(r.duo) })
			if reply := r.openRequest(""); reply.Status != http.StatusAccepted {
				t.Fatalf("open = %+v", reply)
			}
			r.waitIdle()
			got := r.status()
			if got.State != "closed" || got.CooldownUntil != nil || r.duo.count("/auth/v2/auth") != 0 {
				t.Fatalf("status = %+v, pushes %d", got, r.duo.count("/auth/v2/auth"))
			}
			if reply := r.openRequest(""); reply.Status != http.StatusAccepted {
				t.Fatalf("second open = %+v", reply)
			}
			r.waitIdle()
		})
	}
}

// ---- T9：状态文件 ----

func readNoPushUntil(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		NoPushUntil string `json:"noPushUntil"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("state file %q: %v", data, err)
	}
	return state.NoPushUntil
}

// 用例以一次放行的开窗请求结束时，要等推送到达假 Duo：状态文件在那之前写完，
// 否则后台还在写临时目录，用例收尾删目录会失败。
func (r *rig) openAndWaitPush(label string) {
	r.t.Helper()
	if reply := r.openRequest(""); reply.Status != http.StatusAccepted {
		r.t.Fatalf("%s: %+v", label, reply)
	}
	r.duo.waitPush()
}

func assertHeldUntil(t *testing.T, r *rig, until time.Time) {
	t.Helper()
	pushes := r.duo.count("/auth/v2/auth")
	r.clock.Advance(until.Sub(r.clock.Now()) - time.Second)
	if reply := r.openRequest(""); reply.Status != http.StatusConflict || r.duo.count("/auth/v2/auth") != pushes {
		t.Fatalf("one second before %s: %+v", until, reply)
	}
	r.clock.Advance(time.Second)
	r.openAndWaitPush("at " + until.String())
}

func TestWriteGateStateFileSurvivesRestart(t *testing.T) {
	t.Run("push still out", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		start := r.clock.Now()
		r.openRequest("")
		r.duo.waitPush()
		info, err := os.Stat(r.statePath)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("state file: %v %v", info, err)
		}
		want := start.Add(80*time.Second + 2*time.Minute)
		if got, err := time.Parse(time.RFC3339Nano, readNoPushUntil(t, r.statePath)); err != nil || !got.Equal(want) {
			t.Fatalf("noPushUntil = %v (%v), want %s", got, err, want)
		}
		r.restart()
		assertHeldUntil(t, r, want)
	})

	t.Run("denied then cooling down", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		r.openRequest("")
		r.duo.waitPush()
		r.clock.Advance(5 * time.Second)
		terminal := r.clock.Now()
		r.duo.reply("deny", "deny")
		r.waitIdle()
		r.restart()
		assertHeldUntil(t, r, terminal.Add(2*time.Minute))
	})

	t.Run("approved clears it", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		r.openWindow("")
		if got := readNoPushUntil(t, r.statePath); got != "" {
			t.Fatalf("noPushUntil = %q, want empty", got)
		}
		r.restart()
		r.openAndWaitPush("open after restart")
	})

	t.Run("failed clear only waits longer", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		start := r.clock.Now()
		writes := 0
		r.gate.writeState = func(path string, data []byte) error {
			if writes++; writes > 1 {
				return errors.New("disk full")
			}
			return atomicWriteFile(path, data, 0o600)
		}
		r.openWindow("")
		r.restart()
		assertHeldUntil(t, r, start.Add(80*time.Second+2*time.Minute))
	})

	t.Run("no state file", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		r.openAndWaitPush("first open")
	})

}

func TestWriteGateNoPushWithoutTheStateWrite(t *testing.T) {
	t.Run("write fails", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		r.gate.writeState = func(string, []byte) error { return errors.New("read-only filesystem") }
		r.openRequest("")
		r.waitIdle()
		if got := r.status(); got.State != "closed" || got.CooldownUntil != nil || r.duo.count("/auth/v2/auth") != 0 {
			t.Fatalf("status = %+v", got)
		}
		r.gate.writeState = func(path string, data []byte) error { return atomicWriteFile(path, data, 0o600) }
		r.openAndWaitPush("after disk recovers")
	})

	t.Run("write is slower than sendBy", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		r.openWindow("")
		r.closeRequest("")
		before := readNoPushUntil(t, r.statePath)
		slow := true
		r.gate.writeState = func(path string, data []byte) error {
			if slow {
				slow = false
				r.clock.Advance(16 * time.Second)
			}
			return atomicWriteFile(path, data, 0o600)
		}
		r.openRequest("")
		r.waitIdle()
		if got := r.status(); got.State != "closed" || got.CooldownUntil != nil || r.duo.count("/auth/v2/auth") != 1 {
			t.Fatalf("status = %+v, pushes = %d", got, r.duo.count("/auth/v2/auth"))
		}
		if got := readNoPushUntil(t, r.statePath); got != before {
			t.Errorf("noPushUntil = %q, want the previous value %q", got, before)
		}
		r.openAndWaitPush("next open")
	})
}

// T14
func TestWriteGateOpenRequestBody(t *testing.T) {
	r := newRig(t, rigOptions{})
	for _, body := range []string{
		`[]`, `1`, `null`, `"x"`, `{"hours":1}`, `{"minutes":0}`, `{"minutes":-1}`, `{"minutes":1.5}`, `{"minutes":"60"}`,
		`{"minutes":153722868}`, `{"initiator":5}`, `{"initiator":"` + strings.Repeat("名", 33) + `"}`,
		`{"initiator":"a\nb"}`, `{"initiator":"a\u0007"}`, `{} {}`, `{`,
	} {
		if reply := r.openRequest(body); reply.Status != http.StatusBadRequest {
			t.Errorf("open %s: status = %d", body, reply.Status)
		}
	}
	for _, body := range []string{`[]`, `{"who":"x"}`, `{"initiator":"a\tb"}`} {
		if reply := r.closeRequest(body); reply.Status != http.StatusBadRequest {
			t.Errorf("close %s: status = %d", body, reply.Status)
		}
	}
	if r.duo.requests() != 0 {
		t.Fatalf("rejected bodies reached Duo %d times", r.duo.requests())
	}

	start := r.clock.Now()
	push := r.openWindow(`{"minutes":153722867,"initiator":"` + strings.Repeat("名", 32) + `"}`)
	if push.Type != "打开小红书写窗口 153722867 分钟" {
		t.Errorf("push type = %q", push.Type)
	}
	got := r.status()
	want := start.Add(153722867 * time.Minute).Local().Format(time.RFC3339)
	if got.State != "open" || got.ExpiresAt == nil || *got.ExpiresAt != want {
		t.Errorf("window = %+v, want expiresAt %s", got, want)
	}
	if reply := r.call(r.client(testContext(t)), "post_comment_to_feed", comment("很久的窗口")); reply.IsError {
		t.Errorf("write in a huge window: %+v", reply)
	}
}

// T15
func TestWriteGateWithoutDuoOrRecordClient(t *testing.T) {
	r := newRig(t, rigOptions{noDuo: true})
	if reply := r.openRequest(""); reply.Status != http.StatusServiceUnavailable || reply.Error == "" {
		t.Errorf("open without duo = %+v", reply)
	}
	if got := r.status(); got.Status != http.StatusOK || got.State != "closed" {
		t.Errorf("status without duo = %+v", got)
	}

	r = newRig(t, rigOptions{noRecords: true})
	if reply := r.openRequest(""); reply.Status != http.StatusServiceUnavailable {
		t.Errorf("open without records = %+v", reply)
	}
	reply := r.call(r.client(testContext(t)), "post_comment_to_feed", comment("甲"))
	if !reply.IsError || !strings.Contains(reply.Text, "写记录没配好") || len(r.writes.calls()) != 0 {
		t.Errorf("write without records = %+v", reply)
	}
}

// 窗口模式下本地媒体也要先复制到私有目录，执行完删掉。
func TestWriteGateWindowModeStagesLocalMedia(t *testing.T) {
	r := newRig(t, rigOptions{})
	r.openWindow("")
	session := r.client(testContext(t))
	image, sum := r.inboxFile("photo.png", "png-bytes")

	reply := r.call(session, "publish_content", map[string]any{
		"title": "t", "content": "c", "images": []any{"https://example.invalid/x.jpg", image},
	})
	if reply.IsError {
		t.Fatalf("reply = %+v", reply)
	}
	call := r.writes.calls()[0]
	if call.MediaPaths[0] != "https://example.invalid/x.jpg" || call.MediaPaths[1] == image ||
		!strings.HasPrefix(call.MediaPaths[1], r.home+"/media/") || !strings.HasSuffix(call.MediaPaths[1], ".png") ||
		len(call.MediaSHA) != 1 || call.MediaSHA[0] != sum || call.MediaModes[0] != "-rw-------" {
		t.Errorf("staged media = %v %v %v", call.MediaPaths, call.MediaSHA, call.MediaModes)
	}
	if _, err := os.Stat(call.MediaPaths[1]); !os.IsNotExist(err) {
		t.Errorf("private copy left behind: %v", err)
	}

	before := len(r.bridge.messages())
	denied := r.call(session, "publish_with_video", map[string]any{"title": "t", "content": "c", "video": "/etc/hosts"})
	if !denied.IsError || !strings.Contains(denied.Text, "没有执行") {
		t.Errorf("video outside the inbox: %+v", denied)
	}
	if len(r.writes.calls()) != 1 || len(r.bridge.messages()) != before {
		t.Error("a preparation failure executed or was recorded")
	}
}
