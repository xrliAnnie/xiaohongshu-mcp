package main

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xpzouying/xiaohongshu-mcp/xiaohongshu"
)

// 假时钟：Sleep 不真睡，只把时间往前拨，并记下每次睡了多久。
type fakeClock struct {
	mu     sync.Mutex
	t      time.Time
	sleeps []time.Duration
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 15, 13, 0, 0, 0, time.FixedZone("PST", -8*3600))}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sleeps = append(c.sleeps, d)
	c.t = c.t.Add(d)
	return nil
}

func (c *fakeClock) Sleeps() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.sleeps...)
}

// newTestGate 用默认限额造闸门；间隔固定为 gap，方便断言。
func newTestGate(t *testing.T, limits ReadLimits, gap time.Duration) (*ReadGate, *fakeClock) {
	t.Helper()
	clock := newFakeClock()
	g := NewReadGate(limits)
	g.now = clock.Now
	g.sleep = clock.Sleep
	g.jitter = func() time.Duration { return gap }
	return g, clock
}

func queueLen(g *ReadGate) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.queue)
}

// waitFor 轮询条件，最多 5 秒。
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("等待超时: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func mustBegin(t *testing.T, g *ReadGate) func() {
	t.Helper()
	finish, err := g.Begin(context.Background())
	if err != nil {
		t.Fatalf("Begin 失败: %v", err)
	}
	return finish
}

func asLimitError(t *testing.T, err error, kind ReadLimitKind) *ReadLimitError {
	t.Helper()
	var le *ReadLimitError
	if !errors.As(err, &le) {
		t.Fatalf("错误类型 = %T (%v)，want *ReadLimitError", err, err)
	}
	if le.Kind != kind {
		t.Fatalf("Kind = %q，want %q", le.Kind, kind)
	}
	return le
}

// ---- 间隔 ----

func TestReadGateFirstReadStartsWithoutWaiting(t *testing.T) {
	g, clock := newTestGate(t, DefaultReadLimits(), 75*time.Second)

	mustBegin(t, g)()

	if got := clock.Sleeps(); len(got) != 0 {
		t.Fatalf("第一次读取不该等，实际睡了 %v", got)
	}
}

func TestReadGateWaitsGapAfterPreviousRead(t *testing.T) {
	g, clock := newTestGate(t, DefaultReadLimits(), 75*time.Second)

	mustBegin(t, g)() // 读取瞬间完成
	clock.Advance(10 * time.Second)
	mustBegin(t, g)()

	got := clock.Sleeps()
	if len(got) != 1 || got[0] != 65*time.Second {
		t.Fatalf("第二次应补足 75 秒间隔里剩下的 65 秒，实际 %v", got)
	}
}

func TestReadGateGapStartsAtEndOfRead(t *testing.T) {
	g, clock := newTestGate(t, DefaultReadLimits(), 75*time.Second)

	finish := mustBegin(t, g)
	clock.Advance(40 * time.Second) // 读取本身花了 40 秒
	finish()
	mustBegin(t, g)()

	got := clock.Sleeps()
	if len(got) != 1 || got[0] != 75*time.Second {
		t.Fatalf("间隔应从读取结束算起，睡满 75 秒，实际 %v", got)
	}
}

func TestReadGateNoWaitWhenGapAlreadyPassed(t *testing.T) {
	g, clock := newTestGate(t, DefaultReadLimits(), 75*time.Second)

	mustBegin(t, g)()
	clock.Advance(10 * time.Minute)
	mustBegin(t, g)()

	if got := clock.Sleeps(); len(got) != 0 {
		t.Fatalf("间隔早已过去，不该再等，实际睡了 %v", got)
	}
}

func TestReadLimitsGapIsRandomInRange(t *testing.T) {
	g := NewReadGate(DefaultReadLimits())
	seen := map[time.Duration]bool{}
	for i := 0; i < 500; i++ {
		d := g.jitter()
		if d < 60*time.Second || d >= 120*time.Second {
			t.Fatalf("间隔 %v 超出 [60s, 120s)", d)
		}
		seen[d] = true
	}
	if len(seen) < 2 {
		t.Fatalf("500 次抽样只有 %d 个不同值，不是随机", len(seen))
	}

	for _, l := range []ReadLimits{
		{GapMin: 0, GapMax: 0, HourlyMax: 1, Pause: time.Minute},
		{GapMin: 5 * time.Second, GapMax: 5 * time.Second, HourlyMax: 1, Pause: time.Minute},
	} {
		if d := NewReadGate(l).jitter(); d != l.GapMin {
			t.Fatalf("上下限相同时间隔 = %v，want %v", d, l.GapMin)
		}
	}
}

// ---- 排队 ----

func TestReadGateIsFIFOAndSerial(t *testing.T) {
	limits := DefaultReadLimits()
	limits.HourlyMax = 100
	g, _ := newTestGate(t, limits, 0)
	ctx := context.Background()

	first, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu         sync.Mutex
		order      []int
		running    atomic.Int32
		maxRunning atomic.Int32
		wg         sync.WaitGroup
	)
	for i := 1; i <= 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			finish, err := g.Begin(ctx)
			if err != nil {
				t.Errorf("第 %d 个 Begin 失败: %v", i, err)
				return
			}
			n := running.Add(1)
			for {
				m := maxRunning.Load()
				if n <= m || maxRunning.CompareAndSwap(m, n) {
					break
				}
			}
			mu.Lock()
			order = append(order, i)
			mu.Unlock()
			running.Add(-1)
			finish()
		}()
		waitFor(t, fmt.Sprintf("第 %d 个调用进入队列", i), func() bool { return queueLen(g) == i })
	}

	first()
	wg.Wait()

	if fmt.Sprint(order) != "[1 2 3 4]" {
		t.Fatalf("放行顺序 = %v，want [1 2 3 4]", order)
	}
	if maxRunning.Load() != 1 {
		t.Fatalf("同时在读的最多 %d 个，want 1", maxRunning.Load())
	}
}

func TestReadGateCancelWhileQueuedFreesTheSlot(t *testing.T) {
	limits := DefaultReadLimits()
	limits.HourlyMax = 2 // A 在读 + 一个排队位；B 取消后这个位置必须还回来
	g, _ := newTestGate(t, limits, 0)

	finishA := mustBegin(t, g)

	ctxB, cancelB := context.WithCancel(context.Background())
	errB := make(chan error, 1)
	go func() {
		_, err := g.Begin(ctxB)
		errB <- err
	}()
	waitFor(t, "B 进入队列", func() bool { return queueLen(g) == 1 })

	cancelB()
	if err := <-errB; !errors.Is(err, context.Canceled) {
		t.Fatalf("B 的错误 = %v，want context.Canceled", err)
	}
	if n := queueLen(g); n != 0 {
		t.Fatalf("B 取消后队列还剩 %d 个", n)
	}

	doneC := make(chan error, 1)
	go func() {
		finish, err := g.Begin(context.Background())
		if err == nil {
			finish()
		}
		doneC <- err
	}()
	waitFor(t, "C 进入队列", func() bool { return queueLen(g) == 1 })
	finishA()
	if err := <-doneC; err != nil {
		t.Fatalf("C 被拒绝: %v（B 取消后额度没还回来）", err)
	}
}

func TestReadGateCancelRacingHandoffKeepsTheQueueMoving(t *testing.T) {
	limits := DefaultReadLimits()
	limits.HourlyMax = 1000
	g, _ := newTestGate(t, limits, 0)

	succeeded := 1 // 下面每轮的 A 和 C 都必成功；B 成不成功都行，但成功的才该占名额
	for i := 0; i < 200; i++ {
		finishA := mustBegin(t, g)
		ctxB, cancelB := context.WithCancel(context.Background())
		doneB := make(chan struct{})
		var bOK atomic.Bool
		go func() {
			defer close(doneB)
			if finish, err := g.Begin(ctxB); err == nil {
				bOK.Store(true)
				finish()
			}
		}()
		waitFor(t, "B 进入队列", func() bool { return queueLen(g) == 1 })

		// 交棒和取消同时发生：不管谁先，棒都不能丢。
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); finishA() }()
		go func() { defer wg.Done(); cancelB() }()
		wg.Wait()
		<-doneB
		succeeded++ // A
		if bOK.Load() {
			succeeded++
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		finish, err := g.Begin(ctx)
		cancel()
		if err != nil {
			t.Fatalf("第 %d 轮：棒丢了，后面的调用拿不到: %v", i, err)
		}
		succeeded++ // C
		finish()
	}

	g.mu.Lock()
	slots := len(g.slots)
	g.mu.Unlock()
	if slots != succeeded-1 {
		t.Fatalf("记下 %d 个名额，成功的读取有 %d 次：取消的调用占了名额", slots, succeeded-1)
	}
}

// 调用方已经取消时，Begin 不能记名额：即使棒是空的、或者睡醒的同时 ctx 被取消。
func TestReadGateCanceledCallerDoesNotTakeASlot(t *testing.T) {
	g, clock := newTestGate(t, DefaultReadLimits(), time.Minute)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.Begin(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("棒空着、ctx 已取消：err = %v，want context.Canceled", err)
	}

	// 睡醒的同时 ctx 被取消（睡眠函数正常返回，但 ctx 已经取消）。
	mustBegin(t, g)()
	ctx, cancelRace := context.WithCancel(context.Background())
	g.sleep = func(_ context.Context, d time.Duration) error {
		cancelRace()
		clock.Advance(d)
		return nil
	}
	if _, err := g.Begin(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("睡醒时 ctx 已取消：err = %v，want context.Canceled", err)
	}

	g.mu.Lock()
	slots, waiting := len(g.slots), g.waiting
	g.mu.Unlock()
	if slots != 1 || waiting != 0 {
		t.Fatalf("名额 = %d、排队计数 = %d，want 1（只有中间那次成功的读取）和 0", slots, waiting)
	}
	g.sleep = clock.Sleep
	mustBegin(t, g)() // 棒没丢
}

// 记名额和「调用方还在不在」的检查在同一个临界区里：等锁的时候被取消，不能再被记上名额。
func TestReadGateRecordSlotChecksContextUnderTheLock(t *testing.T) {
	g, _ := newTestGate(t, DefaultReadLimits(), 0)
	g.mu.Lock() // 测试占着锁，recordSlot 只能在锁外等

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		close(started)
		_, err := g.recordSlot(ctx)
		result <- err
	}()
	<-started
	for i := 0; i < 2000; i++ { // 让上面的协程跑到抢锁那一步
		runtime.Gosched()
	}
	cancel() // 它已经在等锁了，这时取消
	g.mu.Unlock()

	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("等锁时被取消：err = %v，want context.Canceled", err)
	}
	g.mu.Lock()
	slots := len(g.slots)
	g.mu.Unlock()
	if slots != 0 {
		t.Fatalf("取消的调用占了 %d 个名额", slots)
	}
}

// 排队的调用被暂停叫醒的同时自己也取消：它本来就没有棒，不能再往后传（否则棒被传两次，
// 两个读取同时放出去）。
func TestReadGateWokenByPauseAndCanceledDoesNotPassTheBaton(t *testing.T) {
	limits := DefaultReadLimits()
	limits.HourlyMax = 1000
	for i := 0; i < 200; i++ {
		g, clock := newTestGate(t, limits, 0)
		finishA := mustBegin(t, g) // A 在读，一直持棒

		ctxB, cancelB := context.WithCancel(context.Background())
		doneB := make(chan error, 1)
		go func() {
			_, err := g.Begin(ctxB)
			doneB <- err
		}()
		waitFor(t, "B 进入队列", func() bool { return queueLen(g) == 1 })

		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); g.Limited(461) }()
		go func() { defer wg.Done(); cancelB() }()
		wg.Wait()
		if err := <-doneB; err == nil {
			t.Fatalf("第 %d 轮：B 被暂停叫醒又取消，却成功拿到了读取", i)
		}

		// 暂停过去后，新来的 C 必须排在还没结束的 A 后面，而不是被错误传出的棒直接放行。
		clock.Advance(31 * time.Minute)
		doneC := make(chan error, 1)
		go func() {
			finish, err := g.Begin(context.Background())
			if err == nil {
				finish()
			}
			doneC <- err
		}()
		waitFor(t, "C 排在 A 后面", func() bool { return queueLen(g) == 1 })
		select {
		case err := <-doneC:
			t.Fatalf("第 %d 轮：A 还没结束，C 已经放行（err=%v）：棒被多传了一次", i, err)
		default:
		}
		finishA()
		if err := <-doneC; err != nil {
			t.Fatalf("第 %d 轮：A 结束后 C 应能读取: %v", i, err)
		}
	}
}

// ---- 每小时上限 ----

// 跑满 n 次读取，每次读取耗时 readTime，返回各次开始时刻。
func runReads(t *testing.T, g *ReadGate, clock *fakeClock, n int, readTime time.Duration) []time.Time {
	t.Helper()
	var starts []time.Time
	for i := 0; i < n; i++ {
		finish := mustBegin(t, g)
		starts = append(starts, clock.Now())
		clock.Advance(readTime)
		finish()
	}
	return starts
}

func TestReadGateRejectsOverHourlyMax(t *testing.T) {
	g, clock := newTestGate(t, DefaultReadLimits(), 90*time.Second)

	starts := runReads(t, g, clock, 20, 10*time.Second)
	if clock.Now().Sub(starts[0]) >= time.Hour {
		t.Fatalf("前提不成立：20 次读取没在一小时内完成")
	}
	sleepsBefore := len(clock.Sleeps())

	_, err := g.Begin(context.Background())
	le := asLimitError(t, err, ReadLimitHourly)
	if got := len(clock.Sleeps()); got != sleepsBefore {
		t.Fatalf("超限的调用不该等，却睡了 %d 次", got-sleepsBefore)
	}
	wantRetry := starts[0].Add(10 * time.Second).Add(time.Hour) // 最早一次读取结束 + 1 小时
	if !le.RetryAt.Equal(wantRetry) {
		t.Fatalf("RetryAt = %v，want 窗口内最早一次读取结束 + 1 小时 = %v", le.RetryAt, wantRetry)
	}
	minutes := int((wantRetry.Sub(clock.Now()) + time.Minute - 1) / time.Minute)
	for _, want := range []string{
		"限速", "20 次", fmt.Sprintf("预计 %d 分钟后再试", minutes), wantRetry.Format("15:04 MST"),
	} {
		if !strings.Contains(le.Error(), want) {
			t.Fatalf("错误信息缺少 %q: %s", want, le.Error())
		}
	}

	// 到点后能读。
	clock.Advance(wantRetry.Sub(clock.Now()))
	mustBegin(t, g)()
}

func TestReadGateHourlyMaxCountsQueuedReads(t *testing.T) {
	limits := DefaultReadLimits()
	limits.HourlyMax = 2
	g, _ := newTestGate(t, limits, 0)

	finishA := mustBegin(t, g) // 已开始 1
	doneB := make(chan error, 1)
	go func() {
		finish, err := g.Begin(context.Background())
		if err == nil {
			finish()
		}
		doneB <- err
	}()
	waitFor(t, "B 进入队列", func() bool { return queueLen(g) == 1 }) // 已开始 1 + 排队 1 = 2

	// 带超时：万一没被拒绝会排到队尾，要报失败而不是挂住。
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := g.Begin(ctx)
	asLimitError(t, err, ReadLimitHourly)

	finishA()
	if err := <-doneB; err != nil {
		t.Fatalf("B 被拒绝: %v", err)
	}
}

func TestReadGateHourlyWindowSlides(t *testing.T) {
	limits := DefaultReadLimits()
	limits.HourlyMax = 2
	g, clock := newTestGate(t, limits, time.Minute)

	starts := runReads(t, g, clock, 2, 0)
	_, err := g.Begin(context.Background())
	le := asLimitError(t, err, ReadLimitHourly)
	if !le.RetryAt.Equal(starts[0].Add(time.Hour)) {
		t.Fatalf("RetryAt = %v，want %v", le.RetryAt, starts[0].Add(time.Hour))
	}

	// 第一次读取滑出窗口，只腾出一个位置。
	clock.Advance(le.RetryAt.Sub(clock.Now()))
	mustBegin(t, g)()
	_, err = g.Begin(context.Background())
	asLimitError(t, err, ReadLimitHourly)
}

// 一次读取占着名额直到它结束后 1 小时：读取很慢时，不能因为「开始」已过 1 小时就放行第 21 次平台读取。
func TestReadGateSlotLastsUntilOneHourAfterReadEnds(t *testing.T) {
	limits := DefaultReadLimits()
	limits.HourlyMax = 1
	g, clock := newTestGate(t, limits, 0)

	finish := mustBegin(t, g)
	start := clock.Now()
	clock.Advance(30 * time.Minute) // 这次读取花了 30 分钟
	finish()

	clock.Advance(30 * time.Minute) // 距开始 1 小时，距结束只有 30 分钟
	_, err := g.Begin(context.Background())
	le := asLimitError(t, err, ReadLimitHourly)
	if want := start.Add(30 * time.Minute).Add(time.Hour); !le.RetryAt.Equal(want) {
		t.Fatalf("RetryAt = %v，want 结束 + 1 小时 = %v", le.RetryAt, want)
	}

	clock.Advance(le.RetryAt.Sub(clock.Now()))
	mustBegin(t, g)()
}

// 还在读的那一次一直占着名额，不会因为它开始得早就被当成已过期。
func TestReadGateRunningReadHoldsItsSlot(t *testing.T) {
	limits := DefaultReadLimits()
	limits.HourlyMax = 1
	g, clock := newTestGate(t, limits, 0)

	finish := mustBegin(t, g)
	clock.Advance(2 * time.Hour) // 读取跑了 2 小时还没结束
	_, err := g.Begin(context.Background())
	le := asLimitError(t, err, ReadLimitHourly)
	if want := clock.Now().Add(time.Hour); !le.RetryAt.Equal(want) {
		t.Fatalf("RetryAt = %v，want 至少再等 1 小时 = %v", le.RetryAt, want)
	}
	finish()
}

// 极端配置不能让闸门 panic（finish 持着互斥锁，panic 会让后面的读取全部卡住），也不能把分钟数算溢出。
func TestReadLimitsExtremeValuesDoNotOverflow(t *testing.T) {
	g := NewReadGate(ReadLimits{GapMin: 0, GapMax: time.Duration(1<<63 - 1), HourlyMax: 1, Pause: time.Duration(1<<63 - 1)})
	for i := 0; i < 100; i++ {
		if d := g.jitter(); d < 0 {
			t.Fatalf("间隔为负: %v", d)
		}
	}

	le := &ReadLimitError{Kind: ReadLimitPaused, Status: 461, RetryAt: time.Now(), Wait: time.Duration(1<<63 - 1)}
	if !strings.Contains(le.Error(), "153722868 分钟后再试") {
		t.Fatalf("分钟数溢出: %s", le.Error())
	}
}

// ---- 461 暂停 ----

func TestReadGatePausesAfterLimited(t *testing.T) {
	g, clock := newTestGate(t, DefaultReadLimits(), 0)

	finish := mustBegin(t, g)
	le := g.Limited(461)
	finish()

	wantUntil := clock.Now().Add(30 * time.Minute)
	if le.Kind != ReadLimitPaused || le.Status != 461 || !le.RetryAt.Equal(wantUntil) {
		t.Fatalf("Limited 返回 %+v，want 暂停到 %v", le, wantUntil)
	}
	for _, want := range []string{"小红书限流 461", "已暂停到 " + wantUntil.Format("15:04 MST"), "30 分钟后再试", "不会自动重试"} {
		if !strings.Contains(le.Error(), want) {
			t.Fatalf("错误信息缺少 %q: %s", want, le.Error())
		}
	}

	clock.Advance(10 * time.Minute)
	_, err := g.Begin(context.Background())
	got := asLimitError(t, err, ReadLimitPaused)
	if got.Status != 461 || !got.RetryAt.Equal(wantUntil) || !strings.Contains(got.Error(), "20 分钟后再试") {
		t.Fatalf("暂停期内的拒绝 = %+v (%s)", got, got.Error())
	}
}

func TestReadGateRejectsQueuedReadsAfterLimited(t *testing.T) {
	g, _ := newTestGate(t, DefaultReadLimits(), 0)

	finishA := mustBegin(t, g)
	doneB := make(chan error, 1)
	go func() {
		_, err := g.Begin(context.Background())
		doneB <- err
	}()
	waitFor(t, "B 进入队列", func() bool { return queueLen(g) == 1 })

	g.Limited(461) // A 读到 461，A 还在读：排队的 B 不用等 A 结束，立即拿到原因
	select {
	case err := <-doneB:
		asLimitError(t, err, ReadLimitPaused)
	case <-time.After(5 * time.Second):
		t.Fatal("暂停后排队的调用没有立即返回，还在等棒")
	}
	if n := queueLen(g); n != 0 {
		t.Fatalf("暂停后队列还剩 %d 个", n)
	}
	finishA()

	g.mu.Lock()
	started := len(g.slots)
	g.mu.Unlock()
	if started != 1 {
		t.Fatalf("B 在暂停中被拒，不该记为开始；已开始 = %d，want 1", started)
	}
}

func TestReadGateResumesAfterPause(t *testing.T) {
	g, clock := newTestGate(t, DefaultReadLimits(), 60*time.Second)

	finish := mustBegin(t, g)
	g.Limited(429)
	finish()

	clock.Advance(30 * time.Minute)
	mustBegin(t, g)() // 暂停结束，正常放行（间隔早已过去）

	if got := clock.Sleeps(); len(got) != 0 {
		t.Fatalf("暂停结束后不该再补等，实际睡了 %v", got)
	}
}

// ---- 配置 ----

func TestReadLimitsFromEnvDefaults(t *testing.T) {
	got, errs := ReadLimitsFromEnv(func(string) string { return "" })
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	want := ReadLimits{GapMin: 60 * time.Second, GapMax: 120 * time.Second, HourlyMax: 20, Pause: 30 * time.Minute}
	if got != want {
		t.Fatalf("默认值 = %+v，want %+v", got, want)
	}
}

func TestReadLimitsFromEnvOverrides(t *testing.T) {
	env := map[string]string{
		"XHS_READ_GAP_MIN":     "5s",
		"XHS_READ_GAP_MAX":     "10s",
		"XHS_READ_HOURLY_MAX":  "7",
		"XHS_RATE_LIMIT_PAUSE": "1h",
	}
	got, errs := ReadLimitsFromEnv(func(k string) string { return env[k] })
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	want := ReadLimits{GapMin: 5 * time.Second, GapMax: 10 * time.Second, HourlyMax: 7, Pause: time.Hour}
	if got != want {
		t.Fatalf("覆盖值 = %+v，want %+v", got, want)
	}
}

// 写错的那一项改用它自己的默认值，其他写对的项保持原值：一项写错不能把别的项也放宽。
func TestReadLimitsFromEnvFallsBackPerVariable(t *testing.T) {
	def := DefaultReadLimits()
	cases := []struct {
		name string
		env  map[string]string
		want ReadLimits
		bad  string // 错误里要点名的变量
	}{
		{"暂停写错，每小时上限保持 1",
			map[string]string{"XHS_READ_HOURLY_MAX": "1", "XHS_RATE_LIMIT_PAUSE": "abc"},
			ReadLimits{GapMin: def.GapMin, GapMax: def.GapMax, HourlyMax: 1, Pause: def.Pause}, "XHS_RATE_LIMIT_PAUSE"},
		{"间隔没写单位，其他项保持",
			map[string]string{"XHS_READ_GAP_MIN": "60", "XHS_RATE_LIMIT_PAUSE": "1h"},
			ReadLimits{GapMin: def.GapMin, GapMax: def.GapMax, HourlyMax: def.HourlyMax, Pause: time.Hour}, "XHS_READ_GAP_MIN"},
		{"间隔为负",
			map[string]string{"XHS_READ_GAP_MIN": "-1s", "XHS_READ_HOURLY_MAX": "5"},
			ReadLimits{GapMin: def.GapMin, GapMax: def.GapMax, HourlyMax: 5, Pause: def.Pause}, "XHS_READ_GAP_MIN"},
		{"每小时次数不是数字",
			map[string]string{"XHS_READ_HOURLY_MAX": "many", "XHS_READ_GAP_MAX": "3m"},
			ReadLimits{GapMin: def.GapMin, GapMax: 3 * time.Minute, HourlyMax: def.HourlyMax, Pause: def.Pause}, "XHS_READ_HOURLY_MAX"},
		{"每小时次数为 0",
			map[string]string{"XHS_READ_HOURLY_MAX": "0"}, def, "XHS_READ_HOURLY_MAX"},
		{"暂停为 0",
			map[string]string{"XHS_RATE_LIMIT_PAUSE": "0s"}, def, "XHS_RATE_LIMIT_PAUSE"},
		{"下限写对、上限写错：保留写对的下限",
			map[string]string{"XHS_READ_GAP_MIN": "3m", "XHS_READ_GAP_MAX": "soon"},
			ReadLimits{GapMin: 3 * time.Minute, GapMax: 3 * time.Minute, HourlyMax: def.HourlyMax, Pause: def.Pause}, "XHS_READ_GAP_MAX"},
		{"上限写对、下限写错：保留写对的上限",
			map[string]string{"XHS_READ_GAP_MIN": "soon", "XHS_READ_GAP_MAX": "30s"},
			ReadLimits{GapMin: 30 * time.Second, GapMax: 30 * time.Second, HourlyMax: def.HourlyMax, Pause: def.Pause}, "XHS_READ_GAP_MIN"},
		{"只设下限 3m，上限没设：保留下限，上限跟上来，不算写错",
			map[string]string{"XHS_READ_GAP_MIN": "3m"},
			ReadLimits{GapMin: 3 * time.Minute, GapMax: 3 * time.Minute, HourlyMax: def.HourlyMax, Pause: def.Pause}, ""},
		{"只设上限 30s，下限没设：保留上限，下限降到它，不算写错",
			map[string]string{"XHS_READ_GAP_MAX": "30s"},
			ReadLimits{GapMin: 30 * time.Second, GapMax: 30 * time.Second, HourlyMax: def.HourlyMax, Pause: def.Pause}, ""},
		{"上限小于下限（两项都写对）：两项都回默认",
			map[string]string{"XHS_READ_GAP_MIN": "90s", "XHS_READ_GAP_MAX": "30s", "XHS_READ_HOURLY_MAX": "3"},
			ReadLimits{GapMin: def.GapMin, GapMax: def.GapMax, HourlyMax: 3, Pause: def.Pause}, "XHS_READ_GAP_MAX"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, errs := ReadLimitsFromEnv(func(k string) string { return c.env[k] })
			if got != c.want {
				t.Fatalf("限额 = %+v，want %+v", got, c.want)
			}
			if c.bad == "" { // 只设了一头：合法用法，不报错
				if len(errs) != 0 {
					t.Fatalf("errs = %v，want 没有错误", errs)
				}
				return
			}
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), c.bad) {
				t.Fatalf("errs = %v，want 一条点名 %s 的错误", errs, c.bad)
			}
		})
	}
}

// ---- 读取收尾：settleRead ----

func TestSettleReadReportsTheLimitInsteadOfAnythingElse(t *testing.T) {
	le := &ReadLimitError{Kind: ReadLimitPaused, Status: 461}

	cases := []struct {
		name      string
		recovered any
		err       error
	}{
		{"被取消后返回普通错误", nil, context.Canceled},
		{"被取消后返回部分数据（nil 错误）", nil, nil},
		{"rod Must* 在取消后 panic", "context canceled", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := settleRead(le, c.recovered, c.err); got != error(le) {
				t.Fatalf("settleRead = %v，want 限流错误", got)
			}
		})
	}
}

func TestSettleReadWithoutLimitKeepsTheOriginalOutcome(t *testing.T) {
	boom := errors.New("boom")
	if got := settleRead(nil, nil, boom); got != boom {
		t.Fatalf("普通错误应原样返回，got %v", got)
	}
	if got := settleRead(nil, nil, nil); got != nil {
		t.Fatalf("成功应返回 nil，got %v", got)
	}

	defer func() {
		if r := recover(); r != "rod panic" {
			t.Fatalf("没有限流时 panic 要原样重抛，got %v", r)
		}
	}()
	settleRead(nil, "rod panic", nil)
	t.Fatal("没有重抛 panic")
}

func TestSearchDeadlineDoesNotShortenReadGap(t *testing.T) {
	for _, gap := range []time.Duration{15 * time.Second, 29 * time.Second, 119 * time.Second} {
		t.Run(gap.String(), func(t *testing.T) {
			gate, clock := newTestGate(t, DefaultReadLimits(), gap)
			mustBegin(t, gate)()
			trace := xiaohongshu.NewSearchTrace(0, 1, time.Now())
			ctx, cancel := context.WithCancel(trace.Context(context.Background()))
			defer cancel()
			entered := make(chan time.Duration, 1)
			gate.sleep = func(ctx context.Context, wait time.Duration) error {
				entered <- wait
				<-ctx.Done()
				return context.DeadlineExceeded
			}
			done := make(chan error, 1)
			go func() {
				_, err := gate.Begin(ctx)
				done <- err
			}()
			select {
			case wait := <-entered:
				if wait != gap {
					t.Errorf("wait = %s, want %s", wait, gap)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("did not enter gap")
			}
			cancel()
			if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("gap ended with %v", err)
			}
			if !strings.Contains(trace.Description(), "等读取间隔") {
				t.Fatalf("wrong phase: %s", trace.Description())
			}
			gate.mu.Lock()
			if len(gate.slots) != 1 || gate.waiting != 0 || gate.busy {
				t.Errorf("expired search counted or kept the read slot")
			}
			gate.mu.Unlock()
			gate.sleep = clock.Sleep
			mustBegin(t, gate)()
			if sleeps := clock.Sleeps(); len(sleeps) != 1 || sleeps[0] != gap {
				t.Fatalf("next reader saw a different gap: %v", sleeps)
			}
		})
	}
}
