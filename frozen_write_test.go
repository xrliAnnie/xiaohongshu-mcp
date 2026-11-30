package main

// FLY-6437 §4.4 / §4.6：逐条批准的冻结内容与推送，以及本地媒体的交接。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func publishArgs(images ...any) map[string]any {
	return map[string]any{
		"title": "周末", "content": "两行\n正文", "images": images, "products": []any{"面膜"},
	}
}

// T10
func TestPerActionPushShowsEverythingThatWillRun(t *testing.T) {
	r := newRig(t, rigOptions{perAction: true})
	session := r.client(testContext(t))
	image, sum := r.inboxFile("a.jpg", "original-bytes")

	done := r.callAsync(session, "publish_content", publishArgs(image))
	push := r.duo.waitPush()
	if push.Type != "小红书发帖" {
		t.Errorf("push type = %q", push.Type)
	}
	keys, values := push.fields(t)
	want := []string{"标题", "正文", "话题", "图片", "声明原创", "可见范围", "定时", "商品关键词", "指纹", "发起"}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Errorf("pushinfo keys = %v, want %v", keys, want)
	}
	for key, value := range map[string]string{
		"标题": "周末", "正文": "两行\n正文", "话题": "无", "图片": "1 张（14 字节）", "声明原创": "否",
		"可见范围": "公开可见", "定时": "立即发布", "商品关键词": "面膜（按关键词自动选第一个匹配商品）", "发起": "写入口",
	} {
		if values[key] != value {
			t.Errorf("pushinfo %s = %q, want %q", key, values[key], value)
		}
	}
	if len(values["指纹"]) != 8 {
		t.Errorf("fingerprint = %q", values["指纹"])
	}
	if got := r.status(); got.State != "pending" {
		t.Errorf("state while waiting = %+v", got)
	}

	// 冻结之后改交接目录里的原文件，不影响要执行的副本。
	if err := os.WriteFile(image, []byte("swapped-after-freeze"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.duo.approve()
	reply := waitReply(t, done)
	if reply.IsError {
		t.Fatalf("reply = %+v", reply)
	}
	calls := r.writes.calls()
	if len(calls) != 1 {
		t.Fatalf("calls = %+v", calls)
	}
	req := calls[0].Publish
	if req.Title != "周末" || req.Content != "两行\n正文" || req.Tags == nil || len(req.Tags) != 0 ||
		req.IsOriginal || req.Visibility != "公开可见" || req.ScheduleAt != "" || strings.Join(req.Products, ",") != "面膜" {
		t.Errorf("executed request = %+v", req)
	}
	if calls[0].MediaPaths[0] == image || calls[0].MediaSHA[0] != sum {
		t.Errorf("executed media = %v %v, want a private copy with %s", calls[0].MediaPaths, calls[0].MediaSHA, sum)
	}
	if _, err := os.Stat(calls[0].MediaPaths[0]); !os.IsNotExist(err) {
		t.Errorf("private copy left behind: %v", err)
	}
	records := r.hook.messages()
	if len(records) != 1 || !strings.HasSuffix(records[0], " · 逐条批准") || strings.Contains(records[0], "写窗口") {
		t.Errorf("records = %v", records)
	}
	if got := r.status(); got.State != "closed" || got.PendingID != nil {
		t.Errorf("after execution: %+v", got)
	}
}

func TestPerActionPushFieldsPerAction(t *testing.T) {
	r := newRig(t, rigOptions{perAction: true})
	session := r.client(testContext(t))
	video, _ := r.inboxFile("v.mp4", "12345")
	target := "https://www.xiaohongshu.com/explore/" + testFeedID

	for _, tc := range []struct {
		name, pushType string
		args           map[string]any
		keys           []string
		values         map[string]string
	}{
		{"publish_with_video", "小红书发视频", map[string]any{"title": "v", "content": "c", "video": video, "tags": []any{"a", "b"}},
			[]string{"标题", "正文", "话题", "视频", "可见范围", "定时", "商品关键词", "指纹", "发起"},
			map[string]string{"视频": "1 个（5 字节）", "话题": "a、b", "商品关键词": "无"}},
		{"post_comment_to_feed", "小红书评论", comment("整条评论"),
			[]string{"目标笔记", "评论", "指纹", "发起"}, map[string]string{"目标笔记": target, "评论": "整条评论"}},
		{"reply_comment_in_feed", "小红书回复评论", map[string]any{"feed_id": testFeedID, "xsec_token": testXsecToken, "comment_id": "c7", "user_id": "u9", "content": "回复全文"},
			[]string{"目标笔记", "回复对象", "回复", "指纹", "发起"},
			map[string]string{"回复对象": "评论 c7；找不到这条时回复用户 u9 的评论", "回复": "回复全文"}},
		{"like_feed", "小红书点赞", map[string]any{"feed_id": testFeedID, "xsec_token": testXsecToken}, []string{"目标笔记", "指纹", "发起"}, nil},
		{"like_feed", "小红书取消点赞", map[string]any{"feed_id": testFeedID, "xsec_token": testXsecToken, "unlike": true}, []string{"目标笔记", "指纹", "发起"}, nil},
		{"favorite_feed", "小红书收藏", map[string]any{"feed_id": testFeedID, "xsec_token": testXsecToken}, []string{"目标笔记", "指纹", "发起"}, nil},
		{"favorite_feed", "小红书取消收藏", map[string]any{"feed_id": testFeedID, "xsec_token": testXsecToken, "unfavorite": true}, []string{"目标笔记", "指纹", "发起"}, nil},
		{"delete_cookies", "小红书退出登录", map[string]any{}, []string{"操作", "指纹", "发起"}, nil},
	} {
		done := r.callAsync(session, tc.name, tc.args)
		push := r.duo.waitPush()
		keys, values := push.fields(t)
		if push.Type != tc.pushType || strings.Join(keys, ",") != strings.Join(tc.keys, ",") {
			t.Errorf("%s: type %q keys %v", tc.name, push.Type, keys)
		}
		for key, value := range tc.values {
			if values[key] != value {
				t.Errorf("%s: %s = %q, want %q", tc.name, key, values[key], value)
			}
		}
		if strings.Contains(push.PushInfo, testXsecToken) {
			t.Errorf("%s: pushinfo carries the xsec token", tc.name)
		}
		r.duo.approve()
		if reply := waitReply(t, done); reply.IsError {
			t.Errorf("%s: %+v", tc.name, reply)
		}
		r.waitIdle()
	}
}

func TestPerActionDenialExecutesNothing(t *testing.T) {
	r := newRig(t, rigOptions{perAction: true})
	session := r.client(testContext(t))
	image, _ := r.inboxFile("a.jpg", "x")

	done := r.callAsync(session, "publish_content", publishArgs(image))
	r.duo.waitPush()
	r.duo.reply("deny", "deny")
	reply := waitReply(t, done)
	if !reply.IsError || !strings.Contains(reply.Text, "没有执行") {
		t.Errorf("reply = %+v", reply)
	}
	if len(r.writes.calls()) != 0 || len(r.hook.messages()) != 0 {
		t.Errorf("denied write executed or recorded: %v %v", r.writes.calls(), r.hook.messages())
	}
	if entries, err := os.ReadDir(filepath.Join(r.home, "media")); err != nil || len(entries) != 0 {
		t.Errorf("private copies left: %v %v", entries, err)
	}
	cooled := r.call(session, "post_comment_to_feed", comment("冷却中"))
	if !cooled.IsError || !strings.Contains(cooled.Text, "冷却") || r.duo.count("/auth/v2/auth") != 1 {
		t.Errorf("during cooldown: %+v, pushes %d", cooled, r.duo.count("/auth/v2/auth"))
	}
}

func TestPerActionOneApprovalOneCall(t *testing.T) {
	r := newRig(t, rigOptions{perAction: true})
	session := r.client(testContext(t))
	var fingerprints []string
	for range 2 {
		done := r.callAsync(session, "post_comment_to_feed", comment("同一份内容"))
		_, values := r.duo.waitPush().fields(t)
		fingerprints = append(fingerprints, values["指纹"])
		r.duo.approve()
		if reply := waitReply(t, done); reply.IsError {
			t.Fatalf("reply = %+v", reply)
		}
		r.waitIdle()
	}
	if r.duo.count("/auth/v2/auth") != 2 || len(r.writes.calls()) != 2 || fingerprints[0] != fingerprints[1] {
		t.Errorf("pushes %d writes %d fingerprints %v", r.duo.count("/auth/v2/auth"), len(r.writes.calls()), fingerprints)
	}
	done := r.callAsync(session, "post_comment_to_feed", comment("另一份内容"))
	_, values := r.duo.waitPush().fields(t)
	if values["指纹"] == fingerprints[0] {
		t.Error("different content, same fingerprint")
	}
	r.duo.reply("deny", "deny")
	waitReply(t, done)
}

// 超过 Duo 的 pushinfo 上限（编码后 < 20,000 字节）就不推送。
func TestPerActionRefusesContentTheDuoPushCannotHold(t *testing.T) {
	r := newRig(t, rigOptions{perAction: true})
	session := r.client(testContext(t))

	done := r.callAsync(session, "post_comment_to_feed", comment("a"))
	base := len(r.duo.waitPush().PushInfo)
	r.duo.reply("deny", "deny")
	waitReply(t, done)
	r.waitIdle()
	r.clock.Advance(2 * time.Minute)

	fits := strings.Repeat("a", 1+19999-base)
	done = r.callAsync(session, "post_comment_to_feed", comment(fits))
	if got := len(r.duo.waitPush().PushInfo); got != 19999 {
		t.Fatalf("pushinfo = %d bytes, want 19999", got)
	}
	r.duo.reply("deny", "deny")
	waitReply(t, done)
	r.waitIdle()
	r.clock.Advance(2 * time.Minute)

	before := r.duo.requests()
	reply := r.call(session, "post_comment_to_feed", comment(fits+"a"))
	if !reply.IsError || !strings.Contains(reply.Text, "内容太长") || r.duo.requests() != before {
		t.Errorf("20,000 bytes: reply = %+v, duo requests %d → %d", reply, before, r.duo.requests())
	}
}

func TestPerActionRefusesImageLinksWithoutFetching(t *testing.T) {
	var fetched atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { fetched.Add(1) }))
	t.Cleanup(remote.Close)
	r := newRig(t, rigOptions{perAction: true})

	reply := r.call(r.client(testContext(t)), "publish_content", publishArgs(remote.URL+"/a.jpg"))
	if !reply.IsError || !strings.Contains(reply.Text, "要先放进交接目录") {
		t.Errorf("reply = %+v", reply)
	}
	if fetched.Load() != 0 || r.duo.requests() != 0 {
		t.Errorf("fetched %d, duo requests %d", fetched.Load(), r.duo.requests())
	}
}

func TestPerActionNeedsTheInbox(t *testing.T) {
	r := newRig(t, rigOptions{perAction: true, noInbox: true})
	local := filepath.Join(t.TempDir(), "a.jpg")
	if err := os.WriteFile(local, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	reply := r.call(r.client(testContext(t)), "publish_content", publishArgs(local))
	if !reply.IsError || r.duo.requests() != 0 {
		t.Errorf("reply = %+v, duo requests %d", reply, r.duo.requests())
	}
}

// 冻结期间别的请求把窗口打开了：不推送，直接按窗口内的写执行。
type hookedMedia struct {
	mediaStager
	after func()
}

func (h *hookedMedia) stage(ctx context.Context, id string, inputs []string, inboxOnly bool) (*stagedMedia, error) {
	staged, err := h.mediaStager.stage(ctx, id, inputs, inboxOnly)
	if after := h.after; after != nil {
		h.after = nil
		after()
	}
	return staged, err
}

func TestPerActionWindowOpenedDuringFreeze(t *testing.T) {
	hooked := &hookedMedia{}
	r := newRig(t, rigOptions{perAction: true, wrapMedia: func(inner mediaStager) mediaStager {
		hooked.mediaStager = inner
		return hooked
	}})
	session := r.client(testContext(t))
	hooked.after = func() { r.openWindow(`{"initiator":"Raya"}`) }

	reply := r.call(session, "post_comment_to_feed", comment("刚好开了"))
	if reply.IsError {
		t.Fatalf("reply = %+v", reply)
	}
	if r.duo.count("/auth/v2/auth") != 1 {
		t.Errorf("pushes = %d, want only the window push", r.duo.count("/auth/v2/auth"))
	}
	// 开窗记录是放行之后发的，和这次写的记录谁先到不固定。
	eventually(t, "both records", func() bool { return len(r.hook.messages()) == 2 })
	records := strings.Join(r.hook.messages(), "\n")
	if len(r.writes.calls()) != 1 || !strings.Contains(records, "写窗口还剩") {
		t.Errorf("writes %d records %v", len(r.writes.calls()), records)
	}
}

func TestPerActionCloseCancelsTheWaitingWrite(t *testing.T) {
	r := newRig(t, rigOptions{perAction: true})
	session := r.client(testContext(t))
	done := r.callAsync(session, "post_comment_to_feed", comment("要被撤"))
	r.duo.waitPush()
	if got := r.closeRequest(""); !got.Cancelled {
		t.Fatalf("close = %+v", got)
	}
	r.duo.approve()
	reply := waitReply(t, done)
	if !reply.IsError || !strings.Contains(reply.Text, "已被关窗口取消，没有执行") || len(r.writes.calls()) != 0 {
		t.Errorf("reply = %+v, writes %d", reply, len(r.writes.calls()))
	}
	r.waitIdle()
	if got := r.status(); got.CooldownUntil != nil {
		t.Errorf("cancelled approval started a cooldown: %+v", got)
	}
}

// 客户端只是断线、没发取消：她批准了这一份，就照样执行。
func TestPerActionDisconnectStillExecutesAfterApproval(t *testing.T) {
	r := newRig(t, rigOptions{perAction: true})
	session := openSession(t, r.base+"/write/mcp")

	ctx, cancel := context.WithCancel(context.Background())
	body := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"post_comment_to_feed","arguments":{"feed_id":"` + testFeedID + `","xsec_token":"t","content":"断线"}}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.base+"/write/mcp", bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = mcpHeader(session)
	dropped := make(chan struct{})
	go func() {
		defer close(dropped)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	r.duo.waitPush()
	cancel()
	<-dropped
	r.duo.approve()
	eventually(t, "write after disconnect", func() bool { return len(r.writes.calls()) == 1 })
	eventually(t, "record", func() bool { return len(r.hook.messages()) == 1 })
}

// 客户端发了 notifications/cancelled：停止等待，按“发了 /auth 之后出错”处理。
func TestPerActionCancelNotificationStopsTheWrite(t *testing.T) {
	r := newRig(t, rigOptions{perAction: true})
	session := r.client(testContext(t))
	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan error, 1)
	go func() {
		_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "post_comment_to_feed", Arguments: comment("取消我")})
		returned <- err
	}()
	r.duo.waitPush()
	cancel()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled call did not return")
	}
	eventually(t, "hold timer", func() bool { return r.clock.hasTimerWithin(80 * time.Second) })
	r.duo.approve() // 推送还挂着时她点了批准：服务已经不等了
	if reply := r.openRequest(""); reply.Status != http.StatusConflict {
		t.Fatalf("slot released early: %+v", reply)
	}
	r.clock.Advance(80 * time.Second)
	r.waitIdle()
	if len(r.writes.calls()) != 0 || len(r.hook.messages()) != 0 {
		t.Errorf("cancelled write ran: %v %v", r.writes.calls(), r.hook.messages())
	}
	if reply := r.openRequest(""); reply.Status != http.StatusTooManyRequests {
		t.Errorf("after pushEndBy: %+v", reply)
	}
}

// ---- T11：交接目录 ----

func stageOne(t *testing.T, store mediaStager, path string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	staged, err := store.stage(ctx, newRequestID(), []string{path}, false)
	if err != nil {
		return "", err
	}
	t.Cleanup(staged.remove)
	data, err := os.ReadFile(staged.paths[0])
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if len(staged.files) != 1 || staged.files[0].SHA256 != hex.EncodeToString(sum[:]) || staged.files[0].Bytes != int64(len(data)) {
		t.Errorf("staged files = %+v", staged.files)
	}
	return string(data), nil
}

func TestMediaStoreOnlyTakesRegularFilesDirectlyInTheInbox(t *testing.T) {
	root := t.TempDir()
	inbox := filepath.Join(root, "inbox")
	elsewhere := filepath.Join(root, "elsewhere")
	for _, dir := range []string{inbox, elsewhere, filepath.Join(inbox, "sub"), filepath.Join(inbox, "dir")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, content string) {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(inbox, "ok.jpg"), "inbox-bytes")
	write(filepath.Join(inbox, "sub", "deep.jpg"), "deep")
	write(filepath.Join(elsewhere, "secret"), "service-secret")
	if err := os.Symlink(filepath.Join(elsewhere, "secret"), filepath.Join(inbox, "link.jpg")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(inbox, "linkdir")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(inbox, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := newMediaStore(inbox, filepath.Join(root, "media"))

	if got, err := stageOne(t, store, filepath.Join(inbox, "ok.jpg")); err != nil || got != "inbox-bytes" {
		t.Fatalf("inbox file: %q %v", got, err)
	}
	for _, path := range []string{
		filepath.Join(elsewhere, "secret"), filepath.Join(inbox, "sub", "deep.jpg"), filepath.Join(inbox, "link.jpg"),
		filepath.Join(inbox, "linkdir"), filepath.Join(inbox, "dir"), filepath.Join(inbox, "fifo"),
		filepath.Join(inbox, "..", "elsewhere", "secret"), inbox, "ok.jpg", filepath.Join(inbox, "missing.jpg"), "",
	} {
		started := time.Now()
		if got, err := stageOne(t, store, path); err == nil {
			t.Errorf("%q accepted with content %q", path, got)
		}
		if time.Since(started) > 3*time.Second {
			t.Errorf("%q blocked", path)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(root, "media")); err != nil || len(entries) != 1 {
		t.Errorf("failed stagings left copies: %v %v", entries, err)
	}

	// 启动后把 inbox 改名、换成指向别处的链接：读的仍是原来的目录。
	if err := os.Rename(inbox, inbox+"-moved"); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(elsewhere, "ok.jpg"), "swapped")
	if err := os.Symlink(elsewhere, inbox); err != nil {
		t.Fatal(err)
	}
	if got, err := stageOne(t, store, filepath.Join(inbox, "ok.jpg")); err != nil || got != "inbox-bytes" {
		t.Errorf("after swapping the inbox: %q %v", got, err)
	}
}

func TestMediaStoreWithoutInboxPassesLocalPathsThrough(t *testing.T) {
	store := newMediaStore("", filepath.Join(t.TempDir(), "media"))
	staged, err := store.stage(context.Background(), "0123abcd", []string{"/somewhere/a.jpg", "https://example.invalid/b.jpg"}, false)
	if err != nil || strings.Join(staged.paths, ",") != "/somewhere/a.jpg,https://example.invalid/b.jpg" || len(staged.files) != 0 {
		t.Errorf("passthrough = %+v %v", staged, err)
	}
	if _, err := store.stage(context.Background(), "0123abcd", []string{"/somewhere/a.jpg"}, true); err == nil {
		t.Error("inbox-only staging accepted a local path without an inbox")
	}
}

func TestMediaStoreStopsWhenTheRequestIsCancelled(t *testing.T) {
	root := t.TempDir()
	inbox := filepath.Join(root, "inbox")
	if err := os.Mkdir(inbox, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inbox, "a.mp4"), bytes.Repeat([]byte("v"), 3<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	store := newMediaStore(inbox, filepath.Join(root, "media"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.stage(ctx, "0123abcd", []string{filepath.Join(inbox, "a.mp4")}, false); err == nil {
		t.Fatal("staged under a cancelled request")
	}
	if entries, err := os.ReadDir(filepath.Join(root, "media")); err != nil || len(entries) != 0 {
		t.Errorf("copies left: %v %v", entries, err)
	}
}

// 启动时只清自己留下的请求目录。
func TestMediaStoreClearsLeftoverCopies(t *testing.T) {
	root := filepath.Join(t.TempDir(), "media")
	for _, name := range []string{"deadbeef", "0123abcd", "keep-me"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	newMediaStore("", root).removeLeftovers()
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != "keep-me" {
		t.Errorf("entries = %v %v", entries, err)
	}
}
