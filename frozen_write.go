package main

// FLY-6437：一次写的放行、本地媒体交接、逐条批准的冻结内容与推送。
//
// 本地图片 / 视频只认交接目录里的普通文件，复制到私有目录后才交给浏览器：
// 直接把交接目录里的路径给浏览器，它会再打开一次，校验和读取之间文件可以被换掉。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
	"github.com/xpzouying/xiaohongshu-mcp/pkg/downloader"
	"github.com/xpzouying/xiaohongshu-mcp/xiaohongshu"
)

const (
	toolPublishContent = "publish_content"
	toolPublishVideo   = "publish_with_video"
	toolPostComment    = "post_comment_to_feed"
	toolReplyComment   = "reply_comment_in_feed"
	toolLikeFeed       = "like_feed"
	toolFavoriteFeed   = "favorite_feed"
	toolDeleteCookies  = "delete_cookies"

	visibilityPublic = "公开可见"
	// Duo：pushinfo 编码后必须小于 20,000 字节。
	duoPushInfoLimit = 20000
	digestDomain     = "flywheel:xhs-write:v1\n"
	needInboxMessage = "逐条批准模式下图片要先放进交接目录"
)

// writeSpec 是一次写要执行的全部参数。
type writeSpec struct {
	Issue      string
	Tool       string
	FeedID     string
	XsecToken  string
	CommentID  string
	UserID     string
	Text       string // 评论 / 回复内容
	Title      string
	Content    string
	Tags       []string
	Products   []string
	Images     []string
	Video      string
	ScheduleAt string
	Visibility string
	IsOriginal bool
	Unlike     bool
	Unfavorite bool
}

func (s writeSpec) mediaInputs() []string {
	if s.Tool == toolPublishVideo {
		return []string{s.Video}
	}
	return s.Images
}

// frozen 把省略的参数展开成默认值，并复制切片。
func (s writeSpec) frozen() writeSpec {
	s.Tags = append([]string{}, s.Tags...)
	s.Products = append([]string{}, s.Products...)
	s.Images = slices.Clone(s.Images)
	if s.Visibility == "" && (s.Tool == toolPublishContent || s.Tool == toolPublishVideo) {
		s.Visibility = visibilityPublic
	}
	return s
}

type mediaFile struct {
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

// digest 是批准内容的摘要；字段顺序由结构体固定。本地路径不算内容，媒体按哈希和大小算。
func (s writeSpec) digest(files []mediaFile) string {
	type arguments struct {
		Issue      string   `json:"issue"`
		FeedID     string   `json:"feed_id"`
		XsecToken  string   `json:"xsec_token"`
		CommentID  string   `json:"comment_id"`
		UserID     string   `json:"user_id"`
		Text       string   `json:"text"`
		Title      string   `json:"title"`
		Content    string   `json:"content"`
		Tags       []string `json:"tags"`
		Products   []string `json:"products"`
		ScheduleAt string   `json:"schedule_at"`
		Visibility string   `json:"visibility"`
		IsOriginal bool     `json:"is_original"`
		Unlike     bool     `json:"unlike"`
		Unfavorite bool     `json:"unfavorite"`
	}
	document, _ := json.Marshal(struct { // 只有字符串、布尔和整数，编码不会失败
		Version int         `json:"v"`
		Action  string      `json:"action"`
		Args    arguments   `json:"args"`
		Media   []mediaFile `json:"media"`
	}{1, s.Tool, arguments{
		s.Issue, s.FeedID, s.XsecToken, s.CommentID, s.UserID, s.Text, s.Title, s.Content, s.Tags, s.Products,
		s.ScheduleAt, s.Visibility, s.IsOriginal, s.Unlike, s.Unfavorite,
	}, files})
	sum := sha256.Sum256(append([]byte(digestDomain), document...))
	return hex.EncodeToString(sum[:])
}

func (s writeSpec) actionLabel() string {
	switch s.Tool {
	case toolPublishContent:
		return "发帖"
	case toolPublishVideo:
		return "发视频"
	case toolPostComment:
		return "评论"
	case toolReplyComment:
		return "回复评论"
	case toolLikeFeed:
		if s.Unlike {
			return "取消点赞"
		}
		return "点赞"
	case toolFavoriteFeed:
		if s.Unfavorite {
			return "取消收藏"
		}
		return "收藏"
	case toolDeleteCookies:
		return "退出登录"
	}
	return s.Tool
}

func (s writeSpec) pushType() string { return "小红书" + s.actionLabel() }

// replyTarget 照现有执行逻辑：先按评论 ID 找，找不到再按用户 ID。
func (s writeSpec) replyTarget() string {
	switch {
	case s.CommentID != "" && s.UserID != "":
		return "评论 " + s.CommentID + "；找不到这条时回复用户 " + s.UserID + " 的评论"
	case s.CommentID != "":
		return "评论 " + s.CommentID
	}
	return "用户 " + s.UserID + " 的评论"
}

func (s writeSpec) recordDetails() []string {
	note := "笔记 " + noteURL(s.FeedID)
	switch s.Tool {
	case toolPublishContent, toolPublishVideo:
		visibility := s.Visibility
		if visibility == "" {
			visibility = visibilityPublic
		}
		media := fmt.Sprintf("图片 %d 张", len(s.Images))
		if s.Tool == toolPublishVideo {
			media = "视频 1 个"
		}
		details := []string{"标题" + quoted(s.Title), media, oneLine(visibility)}
		if s.ScheduleAt != "" {
			details = append(details, "定时 "+oneLine(s.ScheduleAt))
		}
		return details
	case toolPostComment:
		return []string{note, quoted(s.Text)}
	case toolReplyComment:
		return []string{note, "回复" + oneLine(s.replyTarget()), quoted(s.Text)}
	case toolLikeFeed, toolFavoriteFeed:
		return []string{note}
	}
	return nil
}

func listOrNone(items []string, note string) string {
	if len(items) == 0 {
		return "无"
	}
	return strings.Join(items, "、") + note
}

// pushFields 是推送里显示的内容：这次会执行的全部参数（访问令牌除外）。
func (s writeSpec) pushFields(files []mediaFile, fingerprint string) []pushField {
	sizes := make([]string, len(files))
	for i, file := range files {
		sizes[i] = fmt.Sprintf("%d 字节", file.Bytes)
	}
	yesNo := map[bool]string{true: "是", false: "否"}
	schedule := s.ScheduleAt
	if schedule == "" {
		schedule = "立即发布"
	}
	products := listOrNone(s.Products, "（按关键词自动选第一个匹配商品）")
	var fields []pushField
	switch s.Tool {
	case toolPublishContent:
		fields = []pushField{
			{"标题", s.Title}, {"正文", s.Content}, {"话题", listOrNone(s.Tags, "")},
			{"图片", fmt.Sprintf("%d 张（%s）", len(files), strings.Join(sizes, "、"))},
			{"声明原创", yesNo[s.IsOriginal]}, {"可见范围", s.Visibility}, {"定时", schedule}, {"商品关键词", products},
		}
	case toolPublishVideo:
		fields = []pushField{
			{"标题", s.Title}, {"正文", s.Content}, {"话题", listOrNone(s.Tags, "")},
			{"视频", fmt.Sprintf("%d 个（%s）", len(files), strings.Join(sizes, "、"))},
			{"可见范围", s.Visibility}, {"定时", schedule}, {"商品关键词", products},
		}
	case toolPostComment:
		fields = []pushField{{"目标笔记", noteURL(s.FeedID)}, {"评论", s.Text}}
	case toolReplyComment:
		fields = []pushField{{"目标笔记", noteURL(s.FeedID)}, {"回复对象", s.replyTarget()}, {"回复", s.Text}}
	case toolLikeFeed, toolFavoriteFeed:
		fields = []pushField{{"目标笔记", noteURL(s.FeedID)}}
	case toolDeleteCookies:
		fields = []pushField{{"操作", "删除服务保存的登录 cookie（退出登录，之后要重新扫码）"}}
	}
	return append(fields, pushField{"单号", s.Issue}, pushField{"指纹", fingerprint}, pushField{"发起", "写入口"})
}

// ---- 媒体交接 ----

type mediaStager interface {
	// stage 把本地媒体复制进这次请求的私有目录。inboxOnly 时不收链接、必须有交接目录。
	stage(ctx context.Context, requestID string, inputs []string, inboxOnly bool) (*stagedMedia, error)
}

type stagedMedia struct {
	dir   string      // 空 = 没复制任何文件
	paths []string    // 和输入一一对应：私有副本路径，或原样的链接 / 开发模式路径
	files []mediaFile // 复制过的文件
}

func (s *stagedMedia) remove() {
	if s.dir == "" {
		return
	}
	if err := os.RemoveAll(s.dir); err != nil {
		logrus.Warnf("删除媒体副本失败: %v", err)
	}
}

type mediaStore struct {
	inbox   string // 空 = 本地开发：本地路径直接用
	inboxFD int    // 启动时打开并一直拿着；-1 = 打不开
	root    string // 私有副本目录
}

func newMediaStore(inbox, root string) *mediaStore {
	store := &mediaStore{inboxFD: -1, root: root}
	if inbox == "" {
		return store
	}
	store.inbox = filepath.Clean(inbox)
	fd, err := openInbox(store.inbox)
	if err != nil {
		logrus.Errorf("交接目录打不开，本地图片和视频不能发: %v", err)
		return store
	}
	store.inboxFD = fd
	return store
}

var requestDirPattern = regexp.MustCompile(`^[0-9a-f]{8}$`)

// removeLeftovers 启动时清掉上次留下的请求目录（只删自己命名的那种）。
func (m *mediaStore) removeLeftovers() {
	entries, err := os.ReadDir(m.root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() && requestDirPattern.MatchString(entry.Name()) {
			if err := os.RemoveAll(filepath.Join(m.root, entry.Name())); err != nil {
				logrus.Warnf("清理媒体副本失败: %v", err)
			}
		}
	}
}

func (m *mediaStore) stage(ctx context.Context, requestID string, inputs []string, inboxOnly bool) (_ *stagedMedia, err error) {
	staged := &stagedMedia{paths: make([]string, len(inputs))}
	defer func() {
		if err != nil {
			staged.remove()
		}
	}()
	for i, input := range inputs {
		isLink := downloader.IsImageURL(input)
		if inboxOnly && (isLink || m.inbox == "") {
			return nil, errors.New(needInboxMessage)
		}
		if isLink || m.inbox == "" {
			staged.paths[i] = input
			continue
		}
		// 只认“交接目录 + 一个文件名”。
		path := filepath.Clean(input)
		if filepath.Dir(path) != m.inbox {
			return nil, errors.Errorf("本地文件要先放进交接目录 %s（不能放子目录）: %s", m.inbox, input)
		}
		name := filepath.Base(path)
		if staged.dir == "" {
			if err := os.MkdirAll(m.root, 0o700); err != nil {
				return nil, errors.Wrap(err, "create private media directory")
			}
			dir := filepath.Join(m.root, requestID)
			if err := os.Mkdir(dir, 0o700); err != nil {
				return nil, errors.Wrap(err, "create private media directory")
			}
			staged.dir = dir
		}
		destination := filepath.Join(staged.dir, fmt.Sprintf("%d%s", i, filepath.Ext(name)))
		file, err := m.copyFromInbox(ctx, name, destination)
		if err != nil {
			return nil, errors.Wrapf(err, "复制 %s", input)
		}
		staged.paths[i] = destination
		staged.files = append(staged.files, file)
	}
	return staged, nil
}

func (m *mediaStore) copyFromInbox(ctx context.Context, name, destination string) (mediaFile, error) {
	var copied mediaFile
	if m.inboxFD < 0 {
		return copied, errors.New("交接目录打不开")
	}
	source, err := openInboxFile(m.inboxFD, name)
	if err != nil {
		return copied, err
	}
	defer source.Close()
	target, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return copied, err
	}
	defer target.Close()
	hash := sha256.New()
	writer := io.MultiWriter(target, hash)
	for {
		if err := ctx.Err(); err != nil {
			return copied, err
		}
		n, err := io.CopyN(writer, source, 1<<20)
		copied.Bytes += n
		if err == io.EOF {
			break
		}
		if err != nil {
			return copied, err
		}
	}
	if err := target.Close(); err != nil {
		return copied, err
	}
	copied.SHA256 = hex.EncodeToString(hash.Sum(nil))
	return copied, nil
}

// ---- 放行 ----

// writeTicket 一次放行过的写：执行用它里面的参数和媒体，结束时记一条。
type writeTicket struct {
	gate            *writeGate
	spec            writeSpec
	media           *stagedMedia
	window          *openWindow // nil = 逐条批准
	requestID       string
	postID          string
	linkUnavailable string
	cause           error // 执行返回的错误
}

func (t *writeTicket) mediaPaths() []string { return t.media.paths }

func (t *writeTicket) fail(err error) { t.cause = err }

func refusal(text string) *MCPToolResult {
	return &MCPToolResult{Content: []MCPContent{{Type: "text", Text: text}}, IsError: true}
}

// 笔记、评论、用户 ID 原样拼进浏览器地址和页面选择器。只有这些字符时，
// 推送和记录里显示的目标才一定就是执行的目标。
var platformID = regexp.MustCompile(`^[0-9A-Za-z_-]*$`)

// admit 决定这次写能不能执行。返回非 nil 的 *MCPToolResult 表示拒绝：没执行，也不记 thread。
func (g *writeGate) admit(ctx context.Context, spec writeSpec) (*writeTicket, *MCPToolResult) {
	for _, id := range []string{spec.FeedID, spec.CommentID, spec.UserID} {
		if !platformID.MatchString(id) {
			return nil, refusal("没有执行：笔记、评论、用户 ID 只能是字母、数字、- 和 _")
		}
	}
	if !issuePattern.MatchString(spec.Issue) {
		return nil, refusal("没有执行：单号格式不对（例如 TIDE-123）")
	}
	if g.records == nil {
		return nil, refusal("没有执行：写记录没配好（Bridge 地址或令牌缺失或无效）")
	}
	if problem := g.records.Check(ctx, spec.Issue); problem != "" {
		return nil, refusal("没有执行，也没有推送：" + problem.message())
	}
	if g.activeWindow() != nil {
		media, err := g.media.stage(ctx, newRequestID(), spec.mediaInputs(), false)
		if err != nil {
			return nil, refusal("没有执行：" + err.Error())
		}
		if rejected := g.checkBeforeWrite(ctx, spec.Issue); rejected != nil {
			media.remove()
			return nil, rejected
		}
		// 复制媒体要时间：开始执行的这一刻窗口还得开着。
		window := g.activeWindow()
		if window == nil {
			media.remove()
			return nil, refusal("准备期间写窗口关了，没有执行（窗口外的写直接拒绝，没有发推送）")
		}
		return &writeTicket{gate: g, spec: spec, media: media, window: window}, nil
	}
	if !g.perAction {
		return nil, refusal(refusedNoWindow)
	}
	return g.admitPerAction(ctx, spec)
}

func (g *writeGate) checkBeforeWrite(ctx context.Context, issue string) *MCPToolResult {
	if problem := g.records.Check(ctx, issue); problem != "" {
		return refusal("没有执行：这张单现在不能记了（" + problem.message() + "）")
	}
	return nil
}

// admitPerAction：先看能不能推 → 冻结 → 推送放得下全文 → 占名额 → 等批准。
// 批准只放行这一次调用，执行的是冻结的这一份。
func (g *writeGate) admitPerAction(ctx context.Context, spec writeSpec) (*writeTicket, *MCPToolResult) {
	if g.duo == nil {
		return nil, refusal("没有执行：写功能没配好（Duo 配置缺失或无效）")
	}
	g.mu.Lock()
	blocked := g.pushBlockedLocked(g.clock.Now())
	g.mu.Unlock()
	if blocked != "" {
		return nil, refusal("没有执行，也没有推送：" + blocked)
	}

	frozen := spec.frozen()
	requestID := newRequestID()
	media, err := g.media.stage(ctx, requestID, frozen.mediaInputs(), true)
	if err != nil {
		return nil, refusal("没有执行：" + err.Error())
	}
	admitted := false
	defer func() {
		if !admitted {
			media.remove()
		}
	}()
	ticket := &writeTicket{gate: g, spec: frozen, media: media, requestID: requestID}

	info := encodePushInfo(frozen.pushFields(media.files, frozen.digest(media.files)[:8]))
	if len(info) >= duoPushInfoLimit {
		return nil, refusal("内容太长，Duo 推送放不下全文；请开写窗口再发（没有推送）")
	}

	g.mu.Lock()
	now := g.clock.Now()
	if g.window != nil && now.Before(g.window.expiresAt) { // 冻结期间窗口开了
		g.mu.Unlock()
		if rejected := g.checkBeforeWrite(ctx, frozen.Issue); rejected != nil {
			return nil, rejected
		}
		g.mu.Lock()
		now = g.clock.Now()
		if g.window != nil && now.Before(g.window.expiresAt) {
			ticket.window = g.window
			g.mu.Unlock()
			admitted = true
			return ticket, nil
		}
	}
	if blocked := g.pushBlockedLocked(now); blocked != "" {
		g.mu.Unlock()
		return nil, refusal("没有执行，也没有推送：" + blocked)
	}
	request := &pushRequest{id: requestID, kind: pushForAction, initiator: "写入口", issue: frozen.Issue}
	g.pending = request
	g.mu.Unlock()

	result := g.runPush(ctx, frozen.pushType(), info)
	cancelled := g.finishPush(request, result)
	logrus.Infof("逐条批准推送 %s: %s（取消: %v）", request.id, result.reason, cancelled)
	switch {
	case cancelled:
		return nil, refusal("这次写已被关窗口取消，没有执行")
	case result.outcome == pushApproved:
		if rejected := g.checkBeforeWrite(ctx, frozen.Issue); rejected != nil {
			return nil, rejected
		}
		admitted = true
		return ticket, nil
	case result.outcome == pushDenied:
		return nil, refusal("没有批准（被拒绝或超时），没有执行；2 分钟内不再推送")
	case result.outcome == pushNotSent:
		return nil, refusal("没有执行：" + result.reason)
	}
	return nil, refusal("推送结果不明（" + result.reason + "），没有执行")
}

// finish 用 defer 调用：正常返回、返回错误、panic 都记一条，然后删媒体副本。
// panic 记完原样抛给外层 withPanicRecovery。
func (t *writeTicket) finish(result **MCPToolResult) {
	if recovered := recover(); recovered != nil {
		category := failureCategory(recovered)
		if category == "操作失败" {
			category = "内部错误"
		}
		t.record(failureNote(category))
		t.media.remove()
		panic(recovered)
	}
	outcome := successNote(t.spec, t.postID, t.linkUnavailable)
	switch {
	case errors.Is(t.cause, xiaohongshu.ErrPublishRejected):
		outcome = "服务报错：" + xiaohongshu.ErrPublishRejected.Error()
	case *result == nil || (*result).IsError || t.cause != nil:
		outcome = failureNote(failureCategory(t.cause))
	}
	if note := t.record(outcome); note != "" && *result != nil {
		(*result).Content = append((*result).Content, MCPContent{Type: "text", Text: note})
	}
	t.media.remove()
}

func (t *writeTicket) suffix() string {
	if t.window == nil {
		return "逐条批准 " + t.requestID
	}
	t.gate.mu.Lock()
	defer t.gate.mu.Unlock()
	remaining := t.window.expiresAt.Sub(t.gate.clock.Now())
	if t.gate.window != t.window || remaining <= 0 {
		return "写窗口 " + t.window.id + " 已关"
	}
	return fmt.Sprintf("写窗口 %s 还剩 %d 分钟（对 Ariel 说「关小红书写窗口」可提前关）", t.window.id, int64(math.Ceil(remaining.Minutes())))
}

// record 发这次写的记录；返回要附在工具结果后面的提示（发成功时为空）。
func (t *writeTicket) record(outcome string) string {
	line := recordLine(t.gate.clock.Now(), t.spec, outcome, t.suffix())
	if problem := t.gate.sendRecord(t.spec.Issue, line); problem != "" {
		return "写记录没发到单串（" + problem.message() + "）。这次写已经执行，不要再调用写工具重发"
	}
	return ""
}
