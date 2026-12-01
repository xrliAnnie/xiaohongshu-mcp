package main

// FLY-6437：每次放行的写、窗口开 / 关，各发一条记录到她的 thread（Discord webhook）。
// 记录只写“请求了什么、服务返回了什么”，不说已发出。发送失败不挡写，不重试。
// webhook URL 带令牌：任何错误和日志都不带 URL。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/xpzouying/xiaohongshu-mcp/configs"
)

const (
	webhookTimeout     = 5 * time.Second
	maxRecordRunes     = 2000
	maxQuotedRunes     = 40
	discordNoEmbedFlag = 4
)

type writeLogger interface {
	// Send 发一条记录；错误只带分类（超时 / HTTP 状态码 / 网络错误）。
	Send(content string) error
}

type discordLogger struct {
	url     string
	client  *http.Client
	timeout time.Duration
}

func newDiscordLogger(config writeLogConfig, client *http.Client) *discordLogger {
	own := http.Client{}
	if client != nil {
		own = *client
	}
	own.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	query := url.Values{"wait": {"true"}, "thread_id": {config.ThreadID}}
	return &discordLogger{url: config.WebhookURL + "?" + query.Encode(), client: &own, timeout: webhookTimeout}
}

func (l *discordLogger) Send(content string) error {
	if runes := []rune(content); len(runes) > maxRecordRunes {
		content = string(runes[:maxRecordRunes-1]) + "…"
	}
	body, err := json.Marshal(map[string]any{
		"content":          content,
		"allowed_mentions": map[string]any{"parse": []string{}},
		"flags":            discordNoEmbedFlag,
	})
	if err != nil {
		return errors.New("网络错误")
	}
	// 独立的 context：客户端断开也照发。
	ctx, cancel := context.WithTimeout(context.Background(), l.timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, l.url, bytes.NewReader(body))
	if err != nil {
		return errors.New("网络错误")
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := l.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return errors.New("超时")
		}
		return errors.New("网络错误")
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64*1024))
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("HTTP %d", response.StatusCode)
	}
	return nil
}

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

func successNote(spec writeSpec) string {
	const done = "服务返回：成功"
	switch spec.Tool {
	case toolPublishContent, toolPublishVideo:
		return done + "（没确认上线，以主页为准）"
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
	parts := []string{"【小红书】" + spec.actionLabel(), now.Local().Format("01-02 15:04")}
	parts = append(parts, spec.recordDetails()...)
	parts = append(parts, result, suffix)
	return strings.Join(parts, " · ")
}
