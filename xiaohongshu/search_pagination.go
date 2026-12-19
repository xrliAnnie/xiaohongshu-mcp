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
		if callerErr := ctx.Err(); callerErr != nil {
			err = callerErr
		} else if errors.Is(err, context.DeadlineExceeded) && slices.ContainsFunc(allFeeds, IsSearchNote) {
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

	if err := ctx.Err(); err != nil {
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
