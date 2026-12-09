package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

const (
	recordCheckTimeout = 20 * time.Second
	recordPostTimeout  = 40 * time.Second
	recordBodyLimit    = 64 * 1024
)

type recordClient struct {
	base, token string
	client      *http.Client
}

func newRecordClient(base, token string, client *http.Client) *recordClient {
	own := http.Client{}
	if client != nil {
		own = *client
	}
	own.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &recordClient{base: base, token: token, client: &own}
}

func loadRecordClient(base string, readToken func(*exec.Cmd) ([]byte, error)) *recordClient {
	if base == "" {
		return nil
	}
	if !recordBridgeURLPattern.MatchString(base) {
		logrus.Warn("写记录配置不可用：地址格式不对")
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "/usr/bin/security", "find-generic-password", "-s", "flywheel-xhs-record", "-a", "bridge-token", "-w")
	output, err := readToken(command)
	if err != nil {
		var status *exec.ExitError
		if errors.As(err, &status) {
			logrus.Warnf("写记录配置不可用：钥匙串读不到（退出码 %d）", status.ExitCode())
		} else {
			logrus.Warn("写记录配置不可用：钥匙串读不到")
		}
		return nil
	}
	token := strings.TrimSuffix(string(output), "\n")
	if !recordTokenPattern.MatchString(token) {
		logrus.Warn("写记录配置不可用：钥匙串内容格式不对")
		return nil
	}
	return newRecordClient(base, token, nil)
}

type recordProblem string

var recordMessages = map[recordProblem]string{
	"not_ariel_issue":     "这张单不是 Ariel 的（没有 Tidal-Echo 标签）",
	"issue_not_found":     "Linear 里没有这张单（或单号已变）",
	"thread_not_found":    "这张单在 Ariel 频道没有讨论串",
	"thread_ambiguous":    "这张单登记了不止一条讨论串",
	"thread_not_ariel":    "这张单的讨论串不在 Ariel 频道",
	"thread_changed":      "这张单的讨论串刚换过",
	"bad_request":         "单号或记录格式不对",
	"unauthorized":        "写记录的令牌对不上（重做上线手册第 1 节）",
	"token_unconfigured":  "写记录的令牌对不上（重做上线手册第 1 节）",
	"ariel_unconfigured":  "Bridge 暂时查不了（ariel_unconfigured）",
	"linear_unavailable":  "Bridge 暂时查不了（linear_unavailable）",
	"discord_unavailable": "Bridge 暂时查不了（discord_unavailable）",
	"discord_failed":      "Discord 没收下",
}

func (p recordProblem) message() string {
	switch p {
	case "bridge_network":
		return "连不上 Bridge"
	case "bridge_timeout":
		return "Bridge 超时"
	default:
		if message, ok := recordMessages[p]; ok {
			return message
		}
		return fmt.Sprintf("Bridge 暂时查不了（%s）", p)
	}
}

func (p recordProblem) badTarget() bool {
	switch p {
	case "bad_request", "issue_not_found", "not_ariel_issue", "thread_not_found", "thread_ambiguous", "thread_not_ariel", "thread_changed":
		return true
	}
	return false
}

func (r *recordClient) Check(ctx context.Context, issue string) recordProblem {
	ctx, cancel := context.WithTimeout(ctx, recordCheckTimeout)
	defer cancel()
	return r.request(ctx, http.MethodGet, "/api/xiaohongshu/record-target?issue="+url.QueryEscape(issue), nil)
}

func (r *recordClient) Post(issue, text string) recordProblem {
	body, _ := json.Marshal(struct {
		Issue string `json:"issue"`
		Text  string `json:"text"`
	}{issue, text})
	// 客户端断开也照发记录。
	ctx, cancel := context.WithTimeout(context.Background(), recordPostTimeout)
	defer cancel()
	return r.request(ctx, http.MethodPost, "/api/xiaohongshu/records", body)
}

func (r *recordClient) request(ctx context.Context, method, path string, body []byte) recordProblem {
	req, err := http.NewRequestWithContext(ctx, method, r.base+path, bytes.NewReader(body))
	if err != nil {
		return "bridge_network"
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := r.client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "bridge_timeout"
		}
		return "bridge_network"
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, recordBodyLimit))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "bridge_timeout"
		}
		return "bridge_network"
	}
	if res.StatusCode == http.StatusOK {
		return ""
	}
	var result struct {
		Error recordProblem `json:"error"`
	}
	if json.Unmarshal(data, &result) == nil {
		if _, ok := recordMessages[result.Error]; ok {
			return result.Error
		}
	}
	return recordProblem(fmt.Sprintf("HTTP %d", res.StatusCode))
}
