package xiaohongshu

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

type searchTraceKey struct{}

type searchStep struct {
	name    string
	started time.Time
}

// SearchTrace records fixed step names without logging request data.
type SearchTrace struct {
	post, search    uint64
	started         time.Time
	mu              sync.Mutex
	current, failed searchStep
	failedAt        time.Time
	timedOut        bool
	opened          bool
}

func NewSearchTrace(post, search uint64, started time.Time) *SearchTrace {
	return &SearchTrace{
		post: post, search: search, started: started,
		current: searchStep{"等工具调度", started},
	}
}

func (t *SearchTrace) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, searchTraceKey{}, t)
}

func SearchTraceFrom(ctx context.Context) *SearchTrace {
	trace, _ := ctx.Value(searchTraceKey{}).(*SearchTrace)
	return trace
}

func (t *SearchTrace) ID() uint64 {
	if t == nil {
		return 0
	}
	return t.search
}

func (t *SearchTrace) Step(name string) {
	if t == nil {
		return
	}
	now := time.Now()
	t.mu.Lock()
	previous := t.current
	outcome := "finished"
	if t.failed == previous {
		outcome = "failed"
	}
	t.current = searchStep{name, now}
	t.mu.Unlock()
	t.entry(previous, now).WithFields(logrus.Fields{"next_step": name, "outcome": outcome}).Info("搜索步骤")
}

func (t *SearchTrace) Opened() {
	if t != nil {
		t.mu.Lock()
		t.opened = true
		t.mu.Unlock()
	}
}

func (t *SearchTrace) Fail(err error) {
	if t == nil || err == nil {
		return
	}
	t.mu.Lock()
	if t.failed.name == "" {
		t.failed = t.current
		t.failedAt = time.Now()
		t.timedOut = errors.Is(err, context.DeadlineExceeded)
	}
	t.mu.Unlock()
}

func (t *SearchTrace) TimedOut() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.timedOut
}

func (t *SearchTrace) snapshot() (searchStep, bool, time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.failed.name != "" {
		return t.failed, t.opened, t.failedAt
	}
	return t.current, t.opened, time.Now()
}

func (t *SearchTrace) Description() string {
	step, opened, stopped := t.snapshot()
	return t.description(step, opened, stopped)
}

func (t *SearchTrace) ResponseFailure(outcome string) string {
	step, opened, stopped := t.snapshot()
	t.entryAt(step, stopped, time.Now()).WithFields(logrus.Fields{"event": "response", "outcome": outcome}).Info("搜索执行")
	return t.description(step, opened, stopped)
}

func (t *SearchTrace) description(step searchStep, opened bool, stopped time.Time) string {
	text := fmt.Sprintf("%s已用 %.1f 秒，累计 %.1f 秒", step.name, stopped.Sub(step.started).Seconds(), time.Since(t.started).Seconds())
	if !opened {
		text += "，本次未打开页面"
	}
	return text
}

func (t *SearchTrace) entry(step searchStep, now time.Time) *logrus.Entry {
	return t.entryAt(step, now, now)
}

func (t *SearchTrace) entryAt(step searchStep, stopped, now time.Time) *logrus.Entry {
	return logrus.WithFields(logrus.Fields{
		"post_seq": t.post, "search_seq": t.search, "step": step.name,
		"step_ms": stopped.Sub(step.started).Milliseconds(), "elapsed_ms": now.Sub(t.started).Milliseconds(),
	})
}

func (t *SearchTrace) Log(event, outcome string) {
	if t == nil {
		return
	}
	step, _, stopped := t.snapshot()
	t.entryAt(step, stopped, time.Now()).WithFields(logrus.Fields{"event": event, "outcome": outcome}).Info("搜索执行")
}

func (t *SearchTrace) Diagnostic(diagnostic string) {
	if t != nil {
		step, _, stopped := t.snapshot()
		t.entryAt(step, stopped, time.Now()).WithField("diagnostic", diagnostic).Info("搜索页面诊断")
	}
}

func (t *SearchTrace) Filters(pending []pendingFilter, limit int) {
	if t != nil {
		filters := make([]string, 0, len(pending))
		for _, pf := range pending {
			filters = append(filters, pf.option)
		}
		step, _, stopped := t.snapshot()
		t.entryAt(step, stopped, time.Now()).WithFields(logrus.Fields{"filters": filters, "limit": limit}).Info("搜索参数")
	}
}

func (t *SearchTrace) Counts(feeds []Feed) {
	if t != nil {
		notes := 0
		for _, feed := range feeds {
			if IsSearchNote(feed) {
				notes++
			}
		}
		step, _, stopped := t.snapshot()
		t.entryAt(step, stopped, time.Now()).WithFields(logrus.Fields{"count": len(feeds), "note_count": notes}).Info("搜索结果数")
	}
}
