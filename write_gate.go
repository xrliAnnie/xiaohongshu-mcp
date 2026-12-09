package main

// FLY-6437：写窗口。窗口只能由她在手机上批准 Duo 推送打开，到期自动关、可提前关；
// 窗口外的写直接拒绝、不推送（逐条批准模式打开时见 frozen_write.go）。
//
// 同一时间只有一条待批推送：推送可能还挂在手机上就一直占着名额。
// 状态都在内存里，只有一个“在此之前不推送”的时刻写进状态文件，让重启不缩短等待。

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
)

const (
	preauthTimeout = 10 * time.Second
	// /auth 最晚在开始尝试后 15 秒发出（sendBy）。
	pushSendWindow = 15 * time.Second
	// sendBy 之后推送最晚再挂 65 秒（Duo 60 秒过期 + 5 秒余量），即 pushEndBy。
	pushLifetime = 65 * time.Second
	// 推送发出去却没批准，之后 2 分钟内不再推送。
	pushCooldown = 2 * time.Minute
	pollInterval = time.Second
)

const (
	windowActions   = "发帖、发视频、评论、回复评论、点赞、取消点赞、收藏、取消收藏、退出登录（删除登录 cookie，之后要重新扫码）"
	unnamedCaller   = "未说明"
	maxInitiator    = 32
	refusedNoWindow = "写窗口没开（窗口外的写直接拒绝，没有发推送）。要开窗口，请让 Raya 开小红书写窗口，她在手机上批准。"
)

type gateClock interface {
	Now() time.Time
	AfterFunc(d time.Duration, f func()) (stop func() bool)
}

type realClock struct{}

// 去掉单调时钟读数：Mac 睡眠时单调时钟不走，到期要按墙钟比。
func (realClock) Now() time.Time { return time.Now().Round(0) }

func (realClock) AfterFunc(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }

type pushKind string

const (
	pushForWindow pushKind = "window"
	pushForAction pushKind = "action"
)

type pushRequest struct {
	id        string
	kind      pushKind
	cancelled bool // 待批期间被 close
	minutes   int64
	initiator string
	issue     string
}

type openWindow struct {
	id        string
	expiresAt time.Time
	minutes   int64
	initiator string
	issue     string
}

type gateConfig struct {
	PerAction      bool
	DefaultMinutes int64
	Duo            duoClient     // nil = Duo 没配好
	Records        *recordClient // nil = 写记录没配好
	Media          mediaStager
	StatePath      string
	Clock          gateClock
}

type writeGate struct {
	perAction      bool
	defaultMinutes int64
	duo            duoClient
	records        *recordClient
	media          mediaStager
	clock          gateClock
	statePath      string
	writeState     func(path string, data []byte) error

	mu            sync.Mutex
	pending       *pushRequest // 至多一个；只由它自己那条推送的结束流程清掉
	holdUntil     time.Time    // 启动时从状态文件读入的“在此之前不推送”
	cooldownUntil time.Time
	window        *openWindow // nil = 关
	savedHold     time.Time   // 状态文件里现在的时刻
}

type gateState struct {
	NoPushUntil string `json:"noPushUntil"`
}

func newWriteGate(config gateConfig) *writeGate {
	clock := config.Clock
	if clock == nil {
		clock = realClock{}
	}
	gate := &writeGate{
		perAction:      config.PerAction,
		defaultMinutes: config.DefaultMinutes,
		duo:            config.Duo,
		records:        config.Records,
		media:          config.Media,
		clock:          clock,
		statePath:      config.StatePath,
		writeState: func(path string, data []byte) error {
			return atomicWriteFile(path, data, 0o600)
		},
	}
	gate.loadState()
	return gate
}

// loadState 读启动前写下的“在此之前不推送”。读不出按没有处理：下一次推送前反正要重写它。
func (g *writeGate) loadState() {
	if g.statePath == "" {
		return
	}
	data, err := os.ReadFile(g.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var state gateState
	var until time.Time
	if err == nil {
		err = json.Unmarshal(data, &state)
	}
	if err == nil && state.NoPushUntil != "" {
		until, err = time.Parse(time.RFC3339Nano, state.NoPushUntil)
	}
	if err != nil {
		logrus.Errorf("写窗口状态文件读不出: %v", err)
		return
	}
	g.savedHold = until
	if until.After(g.clock.Now()) {
		g.holdUntil = until
	}
}

// saveNoPushUntil 写状态文件；零值表示没有限制。
func (g *writeGate) saveNoPushUntil(until time.Time) error {
	if g.statePath == "" {
		return errors.New("no state file configured")
	}
	state := gateState{}
	if !until.IsZero() {
		state.NoPushUntil = until.UTC().Format(time.RFC3339Nano)
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err := g.writeState(g.statePath, data); err != nil {
		return err
	}
	g.mu.Lock()
	g.savedHold = until
	g.mu.Unlock()
	return nil
}

// 只会让等待变长或变短到准确值的后续写：失败只记日志，最多让重启后多等一会儿。
func (g *writeGate) shortenHold(until time.Time) {
	if err := g.saveNoPushUntil(until); err != nil {
		logrus.Warnf("更新写窗口状态文件失败（重启后会多等一会儿）: %v", err)
	}
}

// atomicWriteFile 写临时文件、fsync、改名。
func atomicWriteFile(path string, data []byte, mode os.FileMode) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if err = tmp.Chmod(mode); err != nil {
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	// 改名也要落盘，断电后才不会读回旧状态。
	return syncDirectory(filepath.Dir(path))
}

// 测试用来观察和模拟目录同步。
var syncDirectory = func(dir string) error {
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer handle.Close()
	return handle.Sync()
}

func newRequestID() string {
	var raw [4]byte
	_, _ = rand.Read(raw[:]) // crypto/rand.Read 不返回错误
	return hex.EncodeToString(raw[:])
}

// ---- 推送 ----

type pushOutcome int

const (
	pushNotSent  pushOutcome = iota // 没调 /auth
	pushApproved                    // 她批准了
	pushDenied                      // Duo 给了终态但没批
	pushUnknown                     // 调了 /auth 之后出错，手机上可能还挂着推送
)

type pushResult struct {
	outcome    pushOutcome
	reason     string
	endBy      time.Time // 推送最晚结束的时刻
	approvedAt time.Time // 读到批准的时刻；窗口从这里算
}

func (g *writeGate) sleep(ctx context.Context, d time.Duration) bool {
	woken := make(chan struct{})
	stop := g.clock.AfterFunc(d, func() { close(woken) })
	defer stop()
	select {
	case <-woken:
		return true
	case <-ctx.Done():
		return false
	}
}

// runPush 跑一条推送到结束。顺序：preauth → 记状态文件 → /auth → 长轮询。
func (g *writeGate) runPush(ctx context.Context, pushType, pushInfo string) pushResult {
	preauthCtx, cancelPreauth := context.WithTimeout(ctx, preauthTimeout)
	err := g.duo.Preauth(preauthCtx)
	cancelPreauth()
	if err != nil {
		return pushResult{outcome: pushNotSent, reason: "Duo 预检没通过（" + err.Error() + "），没有推送"}
	}

	attemptedAt := g.clock.Now()
	sendBy := attemptedAt.Add(pushSendWindow)
	endBy := sendBy.Add(pushLifetime)
	g.mu.Lock()
	previous := g.savedHold
	g.mu.Unlock()
	// 这次写同时盖住“推送可能还挂着”和“没批之后的冷却”的最坏情况。写不进就不推。
	if err := g.saveNoPushUntil(endBy.Add(pushCooldown)); err != nil {
		logrus.Errorf("写窗口状态文件写不进去: %v", err)
		return pushResult{outcome: pushNotSent, reason: "状态写不进去，没有推送"}
	}
	if !g.clock.Now().Before(sendBy) || ctx.Err() != nil {
		g.shortenHold(previous)
		return pushResult{outcome: pushNotSent, reason: "没赶上发送时限或请求已取消，没有推送"}
	}

	unknown := func(reason string) pushResult {
		return pushResult{outcome: pushUnknown, reason: reason, endBy: endBy}
	}
	sendCtx, cancelSend := context.WithDeadline(ctx, sendBy)
	txid, err := g.duo.Push(sendCtx, pushType, pushInfo)
	cancelSend()
	if err != nil {
		return unknown(err.Error())
	}
	// 长轮询：状态没变时 Duo 挂住连接，截止时刻就是推送最晚结束的时刻。
	statusCtx, cancelStatus := context.WithDeadline(ctx, endBy)
	defer cancelStatus()
	for {
		started := g.clock.Now()
		decision, err := g.duo.Status(statusCtx, txid)
		now := g.clock.Now()
		switch {
		case err != nil:
			return unknown(err.Error())
		case ctx.Err() != nil:
			return unknown("调用方取消了这次请求")
		case !now.Before(endBy):
			// 过了推送最晚结束的时刻才处理到结果（例如机器睡过去了），不再认。
			return unknown("推送过期之后才读到结果")
		case decision == duoApproved:
			return pushResult{outcome: pushApproved, reason: "已批准", approvedAt: now}
		case decision == duoDenied:
			return pushResult{outcome: pushDenied, reason: "没有批准（被拒绝或超时）"}
		}
		if wait := pollInterval - g.clock.Now().Sub(started); wait > 0 && !g.sleep(statusCtx, wait) {
			return unknown("等待结果时中断")
		}
		if !g.clock.Now().Before(endBy) {
			return unknown("推送过期前没有结果")
		}
	}
}

// finishPush 结算一条推送：放开（或继续占着）名额，批准的开窗请求在这里开窗。
// 返回这次批准是否被 close 撤销。
func (g *writeGate) finishPush(request *pushRequest, result pushResult) (cancelled bool) {
	switch result.outcome {
	case pushApproved:
		g.shortenHold(time.Time{})
		var record string
		g.mu.Lock()
		cancelled = request.cancelled
		g.pending = nil
		if !cancelled && request.kind == pushForWindow {
			record = g.openLocked(request, result.approvedAt)
		}
		g.mu.Unlock()
		g.sendRecord(request.issue, record)
	case pushDenied:
		until := g.clock.Now().Add(pushCooldown)
		g.shortenHold(until)
		g.mu.Lock()
		cancelled = request.cancelled
		g.cooldownUntil = until
		g.pending = nil
		g.mu.Unlock()
	case pushUnknown:
		release := func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.pending == request {
				g.cooldownUntil = g.clock.Now().Add(pushCooldown)
				g.pending = nil
			}
		}
		g.mu.Lock()
		cancelled = request.cancelled
		g.mu.Unlock()
		if remaining := result.endBy.Sub(g.clock.Now()); remaining > 0 {
			g.clock.AfterFunc(remaining, release)
		} else {
			release()
		}
	default: // 没推出去：不冷却
		g.mu.Lock()
		cancelled = request.cancelled
		g.pending = nil
		g.mu.Unlock()
	}
	return cancelled
}

func (g *writeGate) openLocked(request *pushRequest, approvedAt time.Time) string {
	window := &openWindow{
		id:        request.id,
		issue:     request.issue,
		expiresAt: approvedAt.Add(time.Duration(request.minutes) * time.Minute),
		minutes:   request.minutes,
		initiator: request.initiator,
	}
	g.window = window
	// 定时器认指针：旧窗口的定时器碰不到新窗口。
	g.clock.AfterFunc(window.expiresAt.Sub(g.clock.Now()), func() { g.expire(window) })
	return fmt.Sprintf("写窗口 %s 已打开 %d 分钟（到 %s）· 发起（自报）：%s",
		window.id, window.minutes, window.expiresAt.Local().Format("15:04"), window.initiator)
}

func (g *writeGate) expire(window *openWindow) {
	g.mu.Lock()
	current := g.window == window
	if current {
		g.window = nil
	}
	g.mu.Unlock()
	if current {
		g.sendExpiry(window)
	}
}

// 定时器还没触发但墙钟已过期时，由撞见它的请求收尾。
func (g *writeGate) dropExpiredLocked(now time.Time) *openWindow {
	if g.window != nil && !now.Before(g.window.expiresAt) {
		window := g.window
		g.window = nil
		return window
	}
	return nil
}

func (g *writeGate) sendExpiry(window *openWindow) {
	if window != nil {
		g.sendRecord(window.issue, "写窗口 "+window.id+" 已关闭（到期）")
	}
}

// activeWindow 返回此刻开着的窗口。
func (g *writeGate) activeWindow() *openWindow {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.window != nil && g.clock.Now().Before(g.window.expiresAt) {
		return g.window
	}
	return nil
}

// pushBlockedLocked：现在能不能再发一条推送。空串 = 能。
func (g *writeGate) pushBlockedLocked(now time.Time) string {
	switch {
	case g.pending != nil:
		return "还有一条推送在等结果（同一时间只发一条）"
	case now.Before(g.holdUntil):
		return "上一条推送的等待还没过（到 " + g.holdUntil.Local().Format("15:04:05") + "）"
	case now.Before(g.cooldownUntil):
		return "上一条推送没批准，冷却中（到 " + g.cooldownUntil.Local().Format("15:04:05") + "）"
	}
	return ""
}

// sendRecord 发开 / 关窗口的记录；发不出去只记服务日志。
func (g *writeGate) sendRecord(issue, content string) recordProblem {
	if content == "" {
		return ""
	}
	problem := g.records.Post(issue, content)
	if problem != "" {
		logrus.Warnf("写记录没发到单串: %s", problem)
	}
	return problem
}

// ---- 接口 ----

type pushField struct{ key, value string }

// encodePushInfo 按给定顺序做 URL 编码。
func encodePushInfo(fields []pushField) string {
	pairs := make([]string, len(fields))
	for i, field := range fields {
		pairs[i] = url.QueryEscape(field.key) + "=" + url.QueryEscape(field.value)
	}
	return strings.Join(pairs, "&")
}

func (g *writeGate) pushWindow(request *pushRequest) {
	info := encodePushInfo([]pushField{
		{"时长", fmt.Sprintf("%d 分钟", request.minutes)},
		{"期间可做", windowActions},
		{"谁能用", "本机任何程序"},
		{"发起（自报）", request.initiator},
		{"单号", request.issue},
		{"请求", request.id},
	})
	result := g.runPush(context.Background(), fmt.Sprintf("打开小红书写窗口 %d 分钟", request.minutes), info)
	if result.outcome == pushApproved {
		if problem := g.records.Check(context.Background(), request.issue); problem != "" {
			logrus.Warnf("写窗口推送 %s: 批准后这张单不能记了（%s）", request.id, problem)
			g.shortenHold(time.Time{})
			result = pushResult{outcome: pushNotSent, reason: "这张单现在不能记了"}
		}
	}
	cancelled := g.finishPush(request, result)
	logrus.Infof("写窗口推送 %s: %s（取消: %v）", request.id, result.reason, cancelled)
}

type windowView struct {
	State         string  `json:"state"`
	ExpiresAt     *string `json:"expiresAt"`
	Minutes       *int64  `json:"minutes"`
	Initiator     *string `json:"initiator"`
	PendingID     *string `json:"pendingId"`
	Cancelled     bool    `json:"cancelled"`
	CooldownUntil *string `json:"cooldownUntil"`
	Error         string  `json:"error,omitempty"`
}

func localTime(t time.Time) *string {
	text := t.Local().Format(time.RFC3339)
	return &text
}

// state 说的是窗口：被 close 撤掉的推送不会再开窗，所以记作 closed 加 cancelled。
func (g *writeGate) viewLocked(now time.Time) windowView {
	view := windowView{State: "closed"}
	switch {
	case g.window != nil && now.Before(g.window.expiresAt):
		view.State = "open"
		view.ExpiresAt = localTime(g.window.expiresAt)
		view.Minutes, view.Initiator = &g.window.minutes, &g.window.initiator
	case g.pending != nil && !g.pending.cancelled:
		view.State = "pending"
		if g.pending.kind == pushForWindow {
			view.Minutes = &g.pending.minutes
		}
		view.Initiator = &g.pending.initiator
	}
	if g.pending != nil {
		view.PendingID, view.Cancelled = &g.pending.id, g.pending.cancelled
	}
	until := g.cooldownUntil
	if g.holdUntil.After(until) {
		until = g.holdUntil
	}
	if now.Before(until) {
		view.CooldownUntil = localTime(until)
	}
	return view
}

type windowRequest struct {
	minutes   int64 // 0 = 没给
	initiator string
	issue     string
}

// parseWindowRequest 读请求体（可以没有）。close 只用 initiator。
func parseWindowRequest(body io.Reader) (windowRequest, error) {
	request := windowRequest{initiator: unnamedCaller}
	data, err := io.ReadAll(body)
	if err != nil {
		return request, errors.Wrap(err, "请求体读不出")
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return request, nil
	}
	var fields map[string]json.RawMessage
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&fields); err != nil || fields == nil {
		return request, errors.New("请求体要是一个 JSON 对象")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return request, errors.New("请求体要是一个 JSON 对象")
	}
	for name, raw := range fields {
		switch name {
		case "minutes":
			var minutes *int64
			if err := json.Unmarshal(raw, &minutes); err != nil || minutes == nil || !validWindowMinutes(*minutes) {
				return request, errors.Errorf("minutes 要是 1 到 %d 的整数", maxWindowMinutes)
			}
			request.minutes = *minutes
		case "initiator":
			var initiator *string
			if err := json.Unmarshal(raw, &initiator); err != nil || initiator == nil ||
				utf8.RuneCountInString(*initiator) > maxInitiator || strings.ContainsFunc(*initiator, unicode.IsControl) {
				return request, errors.Errorf("initiator 要是不超过 %d 个字符、没有控制字符的文字", maxInitiator)
			}
			if *initiator != "" {
				request.initiator = *initiator
			}
		case "issue":
			var issue *string
			if err := json.Unmarshal(raw, &issue); err != nil || issue == nil {
				return request, errors.New("issue 要是单号字符串")
			}
			request.issue = *issue
		default:
			return request, errors.New("请求体只认 minutes、initiator 和 issue")
		}
	}
	return request, nil
}

func (g *writeGate) reply(c *gin.Context, status int, view windowView, problem string) {
	view.Error = problem
	c.JSON(status, view)
}

func (g *writeGate) readRequest(c *gin.Context) (windowRequest, bool) {
	// 和两个 MCP 入口同一个请求体上限（go-sdk 默认值），超了回 413。
	limited := http.MaxBytesReader(c.Writer, c.Request.Body, mcp.DefaultMaxRequestBodyBytes)
	request, err := parseWindowRequest(limited)
	if err != nil {
		status := http.StatusBadRequest
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return request, false
	}
	return request, true
}

func (g *writeGate) handleStatus(c *gin.Context) {
	g.mu.Lock()
	view := g.viewLocked(g.clock.Now())
	g.mu.Unlock()
	g.reply(c, http.StatusOK, view, "")
}

func (g *writeGate) handleOpen(c *gin.Context) {
	body, ok := g.readRequest(c)
	if !ok {
		return
	}
	if !issuePattern.MatchString(body.issue) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "单号格式不对（例如 TIDE-123）"})
		return
	}
	if g.records == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "写记录没配好"})
		return
	}
	if problem := g.records.Check(c.Request.Context(), body.issue); problem != "" {
		status := http.StatusServiceUnavailable
		if problem.badTarget() {
			status = http.StatusUnprocessableEntity
		}
		c.JSON(status, gin.H{"error": problem.message()})
		return
	}
	minutes := body.minutes
	if minutes == 0 {
		minutes = g.defaultMinutes
	}

	g.mu.Lock()
	now := g.clock.Now()
	expired := g.dropExpiredLocked(now)
	status, problem := http.StatusAccepted, ""
	var request *pushRequest
	switch {
	case g.window != nil:
		status, problem = http.StatusConflict, "写窗口已经开着；要改时长请先关再开"
	case g.pending != nil || now.Before(g.holdUntil):
		status, problem = http.StatusConflict, g.pushBlockedLocked(now)
	case now.Before(g.cooldownUntil):
		status, problem = http.StatusTooManyRequests, g.pushBlockedLocked(now)
	case g.duo == nil:
		status, problem = http.StatusServiceUnavailable, "写功能没配好（Duo 配置缺失或无效）"
	default:
		request = &pushRequest{id: newRequestID(), kind: pushForWindow, minutes: minutes, initiator: body.initiator, issue: body.issue}
		g.pending = request
	}
	view := g.viewLocked(now)
	g.mu.Unlock()

	if request != nil {
		go g.pushWindow(request)
	}
	g.sendExpiry(expired)
	g.reply(c, status, view, problem)
}

// handleClose 关窗口，并把在等的推送标成“批了也不生效”。关只减少能力，不要 Duo。
func (g *writeGate) handleClose(c *gin.Context) {
	body, ok := g.readRequest(c)
	if !ok {
		return
	}
	g.mu.Lock()
	now := g.clock.Now()
	expired := g.dropExpiredLocked(now)
	closed := g.window
	g.window = nil
	if g.pending != nil {
		g.pending.cancelled = true
	}
	view := g.viewLocked(now)
	g.mu.Unlock()

	g.sendExpiry(expired)
	if closed != nil {
		g.sendRecord(closed.issue, "写窗口 "+closed.id+" 已提前关闭 · 发起（自报）："+body.initiator)
	}
	g.reply(c, http.StatusOK, view, "")
}
