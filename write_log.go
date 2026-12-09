package main

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/xpzouying/xiaohongshu-mcp/configs"
)

const maxRecordUnits = 1900
const maxQuotedRunes = 40

// oneLine 把用户写的文字压成一行并截短。
func oneLine(text string) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, strings.ReplaceAll(text, "\r\n", "\n"))
	if runes := []rune(text); len(runes) > maxQuotedRunes {
		return string(runes[:maxQuotedRunes]) + "…"
	}
	return text
}

func quoted(text string) string { return "「" + oneLine(text) + "」" }

// noteURL 笔记链接（不带 xsec_token）。
func noteURL(feedID string) string {
	return configs.BaseURL() + "/explore/" + url.PathEscape(feedID)
}

// failureCategory 只给分类：错误原文可能带访问令牌。
func failureCategory(cause any) string {
	err, ok := cause.(error)
	switch {
	case ok && errors.Is(err, context.DeadlineExceeded):
		return "超时"
	case ok && errors.Is(err, context.Canceled):
		return "已取消"
	}
	return "操作失败"
}

func successNote(spec writeSpec, postID, linkUnavailable string) string {
	const done = "服务返回：成功"
	switch spec.Tool {
	case toolPublishContent, toolPublishVideo:
		if postID != "" {
			return done + "（没确认上线，以主页为准） · 笔记 " + noteURL(postID)
		}
		if linkUnavailable == "" {
			linkUnavailable = "发布回包没有有效的笔记 ID"
		}
		return done + "（发布成功，链接未取到：" + linkUnavailable + "；以主页为准，请勿重发）"
	case toolLikeFeed:
		if spec.Unlike {
			return done + "（本来就没赞时不会改变）"
		}
		return done + "（本来就是已赞时不会改变）"
	case toolFavoriteFeed:
		if spec.Unfavorite {
			return done + "（本来就没收藏时不会改变）"
		}
		return done + "（本来就是已收藏时不会改变）"
	}
	return done
}

func failureNote(category string) string {
	return "服务报错：" + category + "（可能没发出去，也可能已发出，去主页看）"
}

func recordLine(now time.Time, spec writeSpec, result, suffix string) string {
	const separator = " · "
	prefix := spec.actionLabel() + separator + now.Local().Format("01-02 15:04")
	tail := separator + result + separator + suffix
	details := spec.recordDetails()
	if len(details) == 0 {
		return prefix + tail
	}
	prefix += separator
	middle := strings.Join(details, separator)
	budget := maxRecordUnits - utf16Length(prefix) - utf16Length(tail)
	if utf16Length(middle) > budget {
		budget-- // 留一个码元给省略号。
		for index, r := range middle {
			budget -= utf16.RuneLen(r)
			if budget < 0 {
				middle = middle[:index] + "…"
				break
			}
		}
	}
	return prefix + middle + tail
}

func utf16Length(text string) int {
	size := 0
	for _, r := range text {
		size += utf16.RuneLen(r)
	}
	return size
}
