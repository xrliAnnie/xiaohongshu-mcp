package main

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strconv"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/xpzouying/xiaohongshu-mcp/xiaohongshu"
)

// 读取限速（FLY-7828）：所有调用方共用一个闸门，读取一个接一个地发，不能连着刷。
//
//   - 两次读取之间：从上一次结束到下一次开始，随机等 [GapMin, GapMax]。
//   - 滚动 1 小时内最多 HourlyMax 次：一次读取从开始起一直占着名额，到它结束后满 1 小时才释放；
//     排队中的也占名额。超了立即返回，不挂着等。从结束算起，是因为读取前要起浏览器，开始时刻比
//     真正打到站点的时刻早，只有这样任意 1 小时内打到站点的次数才一定不超过上限。
//   - 读取中小红书回 461/429：暂停 Pause，期间所有读取（含排队中的）立即返回原因，不自动重试。
//
// 状态只在内存里，服务重启后清零。

// readWindow 是每小时上限的滚动窗口。
const readWindow = time.Hour

// ReadLimits 是读取限速的四个数字，环境变量见 ReadLimitsFromEnv。
type ReadLimits struct {
	GapMin    time.Duration // 两次读取之间最短间隔
	GapMax    time.Duration // 两次读取之间最长间隔
	HourlyMax int           // 滚动 1 小时内最多读取次数
	Pause     time.Duration // 收到 461/429 后暂停多久
}

// DefaultReadLimits 是 founder 定的默认值：60–120 秒、每小时 20 次、暂停 30 分钟。
func DefaultReadLimits() ReadLimits {
	return ReadLimits{
		GapMin:    60 * time.Second,
		GapMax:    120 * time.Second,
		HourlyMax: 20,
		Pause:     30 * time.Minute,
	}
}

// ReadLimitsFromEnv 从环境变量读取限速配置，没设的用默认值。写错的那一项改用它自己的默认值并在
// 返回的错误里点名，其他写对的项保持原值（一项写错不能把别的项也放宽）；调用方记日志即可。
//
//	XHS_READ_GAP_MIN / XHS_READ_GAP_MAX  时长，如 60s、2m，>= 0，且 MAX >= MIN
//	XHS_READ_HOURLY_MAX                  整数，>= 1
//	XHS_RATE_LIMIT_PAUSE                 时长，> 0
func ReadLimitsFromEnv(getenv func(string) string) (ReadLimits, []error) {
	l := DefaultReadLimits()
	var errs []error

	// duration 返回这一项的值，以及它是不是「明确设了、也写对了」；没设或写错都回默认值。
	duration := func(name string, def time.Duration, ok func(time.Duration) bool, rule string) (time.Duration, bool) {
		v := getenv(name)
		if v == "" {
			return def, false
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s=%q 不是有效时长（例如 90s、30m）: %w", name, v, err))
			return def, false
		}
		if !ok(d) {
			errs = append(errs, fmt.Errorf("%s=%s %s", name, d, rule))
			return def, false
		}
		return d, true
	}
	nonNegative := func(d time.Duration) bool { return d >= 0 }

	var minSet, maxSet bool
	l.GapMin, minSet = duration("XHS_READ_GAP_MIN", l.GapMin, nonNegative, "不能为负")
	l.GapMax, maxSet = duration("XHS_READ_GAP_MAX", l.GapMax, nonNegative, "不能为负")
	if l.GapMax < l.GapMin {
		switch {
		case minSet && !maxSet: // 只有下限是明确设的：保留它，上限跟上来
			l.GapMax = l.GapMin
		case maxSet && !minSet: // 只有上限是明确设的：保留它，下限降到它
			l.GapMin = l.GapMax
		default: // 两项都明确设了却互相矛盾：不知道该信哪个，都回默认
			errs = append(errs, fmt.Errorf("XHS_READ_GAP_MAX=%s 不能小于 XHS_READ_GAP_MIN=%s，两项都改用默认值", l.GapMax, l.GapMin))
			l.GapMin, l.GapMax = DefaultReadLimits().GapMin, DefaultReadLimits().GapMax
		}
	}
	if v := getenv("XHS_READ_HOURLY_MAX"); v != "" {
		if n, err := strconv.Atoi(v); err != nil {
			errs = append(errs, fmt.Errorf("XHS_READ_HOURLY_MAX=%q 不是整数: %w", v, err))
		} else if n < 1 {
			errs = append(errs, fmt.Errorf("XHS_READ_HOURLY_MAX=%d 至少为 1", n))
		} else {
			l.HourlyMax = n
		}
	}
	l.Pause, _ = duration("XHS_RATE_LIMIT_PAUSE", l.Pause, func(d time.Duration) bool { return d > 0 }, "必须大于 0")
	return l, errs
}

// ReadLimitKind 区分两种限流：小红书那边限流导致的暂停，和我们自己的每小时上限。
type ReadLimitKind string

const (
	ReadLimitPaused ReadLimitKind = "paused"
	ReadLimitHourly ReadLimitKind = "hourly"
)

// ReadLimitError 是读取被限速时返回给调用方的错误；Error() 的文字会原样出现在工具结果里。
type ReadLimitError struct {
	Kind    ReadLimitKind
	Status  int           // 仅 Paused：小红书返回的状态码（461 或 429）
	Max     int           // 仅 Hourly：每小时上限
	RetryAt time.Time     // 最早能再读的时刻
	Wait    time.Duration // 出错时距 RetryAt 还有多久
}

func (e *ReadLimitError) Error() string {
	at := e.RetryAt.Format("15:04 MST")
	minutes := int(e.Wait / time.Minute)
	if e.Wait%time.Minute != 0 || minutes < 1 {
		minutes++
	}
	if e.Kind == ReadLimitPaused {
		return fmt.Sprintf("小红书限流 %d，已暂停到 %s（%d 分钟后再试）。暂停期间不向小红书发读取请求，也不会自动重试。retry_at=%s",
			e.Status, at, minutes, e.RetryAt.Format(time.RFC3339))
	}
	return fmt.Sprintf("限速：滚动 1 小时内最多 %d 次读取，已用完；预计 %d 分钟后再试（约 %s 起可读）。retry_at=%s",
		e.Max, minutes, at, e.RetryAt.Format(time.RFC3339))
}

// ReadGate 是全进程共用的读取闸门。
type ReadGate struct {
	limits ReadLimits

	// 时钟、睡眠、随机数是字段，测试里替换。
	now    func() time.Time
	sleep  func(ctx context.Context, d time.Duration) error
	jitter func() time.Duration

	mu           sync.Mutex
	busy         bool          // 有人持棒（正在等间隔或正在读取）
	queue        []*turnWaiter // 等棒的调用，按到达顺序
	waiting      int           // 已通过入口检查、还没开始读取的调用数（含持棒等间隔的）
	slots        []*readSlot   // 窗口内占着名额的读取，按开始时间升序（读取是串行的，结束时间也升序）
	nextAllowed  time.Time     // 下一次读取最早可开始的时刻
	pausedUntil  time.Time
	pausedStatus int
}

// turnWaiter 是排队等棒的一个调用。被叫醒有两种：前一个持棒者交棒（rejected 为空，棒归它），
// 或读到 461/429 的暂停把整个队列一起叫醒（rejected 有值，没有棒）。
type turnWaiter struct {
	ch       chan struct{}
	rejected *ReadLimitError // 由 Limited 在持锁时写入，之后才 close(ch)
}

// readSlot 是一次读取占的名额：开始时就占，结束后满 readWindow 才释放。
type readSlot struct {
	endedAt time.Time // 零值表示还在读
}

// NewReadGate 用真实时钟造闸门。
func NewReadGate(l ReadLimits) *ReadGate {
	return &ReadGate{
		limits: l,
		now:    time.Now,
		sleep:  sleepContext,
		jitter: func() time.Duration {
			if l.GapMax <= l.GapMin {
				return l.GapMin
			}
			return l.GapMin + rand.N(l.GapMax-l.GapMin) // [GapMin, GapMax)
		},
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Begin 等到轮到自己并满足间隔，然后返回 finish；调用方读完（成功、失败、panic 都要）必须调 finish，
// 否则后面的调用永远排不到。暂停中或每小时上限用完时立即返回 *ReadLimitError；ctx 取消则放弃排队。
func (g *ReadGate) Begin(ctx context.Context) (finish func(), err error) {
	trace := xiaohongshu.SearchTraceFrom(ctx)
	trace.Step("检查读取名额")
	defer func() { trace.Fail(err) }()
	// 准入检查和排队在同一个临界区里完成，先到的一定排在前面。
	g.mu.Lock()
	if err := g.rejectLocked(g.now()); err != nil {
		g.mu.Unlock()
		return nil, err
	}
	g.waiting++
	var turn *turnWaiter
	if g.busy {
		turn = &turnWaiter{ch: make(chan struct{})}
		g.queue = append(g.queue, turn)
	} else {
		g.busy = true
	}
	g.mu.Unlock()

	if turn != nil {
		trace.Step("等前一次读取结束")
		if err := g.waitTurn(ctx, turn); err != nil {
			g.leaveWaiting()
			return nil, err
		}
	}

	// 持棒。排队期间前一次读取可能读到了 461，先复查。
	g.mu.Lock()
	now := g.now()
	if err := g.pausedLocked(now); err != nil {
		g.waiting--
		g.mu.Unlock()
		g.releaseTurn()
		return nil, err
	}
	wait := g.nextAllowed.Sub(now)
	g.mu.Unlock()

	if wait > 0 {
		trace.Step("等读取间隔")
		logrus.Infof("读取限速：等 %s 后开始", wait.Round(time.Second))
		if err := g.sleep(ctx, wait); err != nil {
			g.leaveWaiting()
			g.releaseTurn()
			return nil, err
		}
	}

	// 交棒或睡醒的同时调用方可能已经取消：不记名额，也不去开浏览器。
	slot, err := g.recordSlot(ctx)
	if err != nil {
		g.releaseTurn()
		return nil, err
	}
	return func() { g.finish(slot) }, nil
}

// recordSlot 在临界区里先确认调用方还在、再记名额：检查和记录之间不隔着抢锁，
// 等锁时被取消的调用不会被记上。取消发生在记完名额之后，读取已经放行，名额照算。
func (g *ReadGate) recordSlot(ctx context.Context) (*readSlot, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.waiting--
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	slot := &readSlot{}
	g.slots = append(g.slots, slot)
	return slot, nil
}

// Limited 记下小红书回了 461/429：暂停所有读取，返回写明原因和恢复时刻的错误。
func (g *ReadGate) Limited(status int) *ReadLimitError {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pausedUntil = g.now().Add(g.limits.Pause)
	g.pausedStatus = status
	logrus.Warnf("小红书限流 %d，暂停读取到 %s", status, g.pausedUntil.Format(time.RFC3339))
	le := &ReadLimitError{Kind: ReadLimitPaused, Status: status, RetryAt: g.pausedUntil, Wait: g.limits.Pause}

	// 排队的调用不用等这次读取收尾才知道：立即带着原因返回。棒还在读取者手里，它结束时再释放。
	for _, w := range g.queue {
		w.rejected = le
		close(w.ch)
	}
	g.queue = nil
	return le
}

// finish 记下读取结束的时刻（名额从此刻起再占 1 小时），从此刻起抽一个随机间隔，再把棒交给队首。
func (g *ReadGate) finish(slot *readSlot) {
	g.mu.Lock()
	now := g.now()
	slot.endedAt = now
	g.nextAllowed = now.Add(g.jitter())
	g.mu.Unlock()
	g.releaseTurn()
}

func (g *ReadGate) leaveWaiting() {
	g.mu.Lock()
	g.waiting--
	g.mu.Unlock()
}

// rejectLocked 是入口检查：暂停中，或窗口内已开始 + 排队中的已达上限，立即拒绝。
func (g *ReadGate) rejectLocked(now time.Time) error {
	if err := g.pausedLocked(now); err != nil {
		return err
	}
	for len(g.slots) > 0 && !g.slots[0].endedAt.IsZero() && !g.slots[0].endedAt.After(now.Add(-readWindow)) {
		g.slots = g.slots[1:]
	}
	if len(g.slots)+g.waiting < g.limits.HourlyMax {
		return nil
	}
	// 最早一次读取结束满 1 小时就腾出一个位置。最早的还在读，或窗口里一个都没有（全在排队）时，
	// 取「现在 + 1 小时」作估计：真正的时刻取决于读取何时结束，排队的调用取消还会让名额更早空出来。
	retryAt := now.Add(readWindow)
	if len(g.slots) > 0 && !g.slots[0].endedAt.IsZero() {
		retryAt = g.slots[0].endedAt.Add(readWindow)
	}
	return &ReadLimitError{Kind: ReadLimitHourly, Max: g.limits.HourlyMax, RetryAt: retryAt, Wait: retryAt.Sub(now)}
}

func (g *ReadGate) pausedLocked(now time.Time) error {
	if !now.Before(g.pausedUntil) {
		return nil
	}
	return &ReadLimitError{Kind: ReadLimitPaused, Status: g.pausedStatus, RetryAt: g.pausedUntil, Wait: g.pausedUntil.Sub(now)}
}

// waitTurn 等棒：棒由前一个持有者的 releaseTurn 按到达顺序直接交给队首；暂停时整个队列被叫醒、没有棒。
func (g *ReadGate) waitTurn(ctx context.Context, w *turnWaiter) error {
	select {
	case <-w.ch:
	case <-ctx.Done():
		g.mu.Lock()
		for i, c := range g.queue {
			if c == w {
				g.queue = append(g.queue[:i], g.queue[i+1:]...)
				g.mu.Unlock()
				return ctx.Err()
			}
		}
		rejected := w.rejected
		g.mu.Unlock()
		// 取消的同时已被叫醒：交过来的棒不要，往后传；被暂停叫醒的本来就没有棒。
		if rejected == nil {
			g.releaseTurn()
		}
		return ctx.Err()
	}

	g.mu.Lock()
	rejected := w.rejected
	g.mu.Unlock()
	if rejected != nil {
		return rejected
	}
	return nil
}

func (g *ReadGate) releaseTurn() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.queue) == 0 {
		g.busy = false
		return
	}
	w := g.queue[0]
	g.queue = g.queue[1:]
	close(w.ch)
}
