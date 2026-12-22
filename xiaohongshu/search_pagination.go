package xiaohongshu

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/go-rod/rod"
	"github.com/sirupsen/logrus"
)

// ErrRendererCrashed 是页面渲染进程崩溃时取消本次读取的原因（context.Cause）。
var ErrRendererCrashed = errors.New("页面渲染进程崩溃")

// readCancel 一次读出读取为什么被取消，判断都用这一份：分两次读的话，崩溃可能正好落在中间。
// crashed 是渲染进程崩溃（已经读到的数据照常返回）；callerErr 是调用方自己的取消或期限。
// 先读 Err 再读 Cause：Err 非空时原因已经定下。
func readCancel(ctx context.Context) (crashed bool, callerErr error) {
	err := ctx.Err()
	if err == nil {
		return false, nil
	}
	if errors.Is(context.Cause(ctx), ErrRendererCrashed) {
		return true, nil
	}
	return false, err
}

// scrollAndCollectFeeds 滚动页面加载更多搜索结果，按 Feed.ID 去重
func scrollAndCollectFeeds(ctx context.Context, page *rod.Page, initialFeeds []Feed, limit int) ([]Feed, error) {
	trace := SearchTraceFrom(ctx)

	seen := make(map[string]bool, len(initialFeeds))
	var allFeeds []Feed
	for _, f := range initialFeeds {
		if !seen[f.ID] {
			seen[f.ID] = true
			allFeeds = append(allFeeds, f)
		}
	}

	stop := func(step string, err error) ([]Feed, error) {
		crashed, callerErr := readCancel(ctx)
		if callerErr != nil {
			err = callerErr
		} else if (crashed || errors.Is(err, context.DeadlineExceeded)) && slices.ContainsFunc(allFeeds, IsSearchNote) {
			// 内层超时或渲染进程崩溃：已拿到的真实笔记按部分结果返回，沿用同一个部分结果标记。
			trace.Log("pagination", "inner_timeout_partial")
			return allFeeds, nil
		}
		trace.Fail(err)
		return nil, browserStepErrorWithTrace(page, trace, step, err, nil)
	}

	const maxStale = 5
	staleCount := 0

	for staleCount < maxStale && len(allFeeds) < limit {
		step := "滚动搜索结果"
		trace.Step(step)
		if err := page.GetContext().Err(); err != nil {
			return stop(step, err)
		}
		if _, err := page.Eval(`() => window.scrollBy(0, 1500)`); err != nil {
			return stop(step, err)
		}

		step = "等翻页结果稳定"
		trace.Step(step)
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-page.GetContext().Done():
			timer.Stop()
			return stop(step, page.GetContext().Err())
		case <-timer.C:
		}
		if err := page.WaitStable(time.Second); err != nil {
			return stop(step, err)
		}

		step = "重读搜索结果"
		trace.Step(step)
		obj, err := page.Eval(readFeedsJS)
		if err != nil {
			return stop(step, err)
		}

		raw := obj.Value.String()
		if raw == "" {
			staleCount++
			continue
		}

		var feeds []Feed
		if err := json.Unmarshal([]byte(raw), &feeds); err != nil {
			trace.Log("pagination", "invalid_feeds")
			staleCount++
			continue
		}

		newCount := 0
		for _, f := range feeds {
			if !seen[f.ID] {
				seen[f.ID] = true
				allFeeds = append(allFeeds, f)
				newCount++
			}
		}

		if newCount == 0 {
			staleCount++
		} else {
			staleCount = 0
		}

		logrus.Infof("翻页: 本次新增 %d 条, 总计 %d/%d", newCount, len(allFeeds), limit)
	}

	if _, err := readCancel(ctx); err != nil {
		return stop("翻页结束", err)
	}
	if len(allFeeds) > limit {
		allFeeds = allFeeds[:limit]
	}
	return allFeeds, nil
}

func IsSearchNote(feed Feed) bool {
	return feed.ID != "" && feed.NoteCard.Type != ""
}

// readFeedsJS 读取 __INITIAL_STATE__ 中 feeds 数据的 JS 脚本
const readFeedsJS = `() => {
	if (window.__INITIAL_STATE__ &&
	    window.__INITIAL_STATE__.search &&
	    window.__INITIAL_STATE__.search.feeds) {
		const feeds = window.__INITIAL_STATE__.search.feeds;
		const feedsData = feeds.value !== undefined ? feeds.value : feeds._value;
		if (feedsData) {
			return JSON.stringify(feedsData);
		}
	}
	return "";
}`
