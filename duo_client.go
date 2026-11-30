package main

// FLY-6437：Duo Auth API 小客户端。v5 签名和判定照抄 flywheel 总钥匙的生产实现
// （scripts/keys-broker/master_key_http.py、master_key_duo.py）。不重试。
// Duo 返回的原文可能含敏感内容：错误只带分类。

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf16"
)

type duoDecision int

const (
	duoUnknown duoDecision = iota
	duoWaiting
	duoApproved
	duoDenied
)

type duoClient interface {
	// Preauth 确认现在能给配置里的那台设备发推送。
	Preauth(ctx context.Context) error
	// Push 发一条异步推送，返回 txid。
	Push(ctx context.Context, pushType, pushInfo string) (string, error)
	// Status 长轮询一次结果。
	Status(ctx context.Context, txid string) (duoDecision, error)
}

type duoError string

func (e duoError) Error() string { return "duo: " + string(e) }

const duoMaxResponse = 65536

var duoTxidPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,128}$`)

type duoAuthClient struct {
	config duoConfig
	http   *http.Client
	now    func() time.Time
}

func newDuoAuthClient(config duoConfig, client *http.Client) *duoAuthClient {
	own := http.Client{}
	if client != nil {
		own = *client
	}
	// 不跟重定向：签名不发到别处。
	own.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &duoAuthClient{config: config, http: &own, now: time.Now}
}

func duoDate(t time.Time) string {
	return t.UTC().Format("Mon, 02 Jan 2006 15:04:05") + " -0000"
}

// asciiJSON 对应 Python json.dumps(sort_keys=True, separators=(",", ":"))。
func asciiJSON(params map[string]string) []byte {
	var raw bytes.Buffer
	encoder := json.NewEncoder(&raw)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(params) // map[string]string 编码不会失败
	var out strings.Builder
	for _, r := range strings.TrimSuffix(raw.String(), "\n") {
		switch {
		case r < 0x7f:
			out.WriteRune(r)
		case r > 0xffff:
			high, low := utf16.EncodeRune(r)
			fmt.Fprintf(&out, `\u%04x\u%04x`, high, low)
		default:
			fmt.Fprintf(&out, `\u%04x`, r)
		}
	}
	return []byte(out.String())
}

// duoCanonical 是 v5 的待签名串：date、method、host、path、query、sha512(body)、sha512("")。
func duoCanonical(method, host, path string, params map[string]string, date string) (string, []byte, string) {
	var body []byte
	query := ""
	if method == http.MethodGet {
		keys := make([]string, 0, len(params))
		for key := range params {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		escape := func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }
		pairs := make([]string, 0, len(keys))
		for _, key := range keys {
			pairs = append(pairs, escape(key)+"="+escape(params[key]))
		}
		query = strings.Join(pairs, "&")
	} else {
		body = asciiJSON(params)
	}
	sum := func(data []byte) string { digest := sha512.Sum512(data); return hex.EncodeToString(digest[:]) }
	canonical := strings.Join([]string{date, method, host, path, query, sum(body), sum(nil)}, "\n")
	return canonical, body, query
}

func duoSign(method, host, path string, params map[string]string, date, skey string) (body []byte, query, digest string) {
	canonical, body, query := duoCanonical(method, host, path, params, date)
	mac := hmac.New(sha512.New, []byte(skey))
	mac.Write([]byte(canonical))
	return body, query, hex.EncodeToString(mac.Sum(nil))
}

// call 发一个请求；ctx 的截止时刻就是这个请求的截止时刻。
func (c *duoAuthClient) call(ctx context.Context, method, path string, params map[string]string) (map[string]any, error) {
	date := duoDate(c.now())
	body, query, digest := duoSign(method, c.config.APIHost, path, params, date, c.config.SKey)
	target := "https://" + c.config.APIHost + path
	if query != "" {
		target += "?" + query
	}
	request, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, duoError("request")
	}
	request.Header.Set("Date", date)
	request.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(c.config.IKey+":"+digest)))
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, duoError("timeout")
		}
		return nil, duoError("network")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, duoError(fmt.Sprintf("http_%d", response.StatusCode))
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, duoMaxResponse+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, duoError("timeout")
		}
		return nil, duoError("network")
	}
	var reply struct {
		Stat     string         `json:"stat"`
		Response map[string]any `json:"response"`
	}
	if len(data) > duoMaxResponse || json.Unmarshal(data, &reply) != nil || reply.Stat != "OK" || reply.Response == nil {
		return nil, duoError("provider_format")
	}
	return reply.Response, nil
}

// Preauth：result 必须是 auth；设备列表里恰好一个是配置的设备且能收推送。
func (c *duoAuthClient) Preauth(ctx context.Context) error {
	reply, err := c.call(ctx, http.MethodPost, "/auth/v2/preauth", map[string]string{"username": c.config.Username})
	if err != nil {
		return err
	}
	if _, verified := reply["verification_code"]; verified {
		return duoError("policy_requires_verified")
	}
	if _, pending := reply["txid"]; pending {
		return duoError("policy_requires_verified")
	}
	if reply["result"] != "auth" {
		return duoError("preauth_refused")
	}
	devices, ok := reply["devices"].([]any)
	if !ok {
		return duoError("device_mismatch")
	}
	var matched []map[string]any
	for _, item := range devices {
		device, ok := item.(map[string]any)
		if !ok {
			return duoError("device_mismatch")
		}
		if device["device"] == c.config.Device {
			matched = append(matched, device)
		}
	}
	if len(matched) != 1 {
		return duoError("device_mismatch")
	}
	capabilities, ok := matched[0]["capabilities"].([]any)
	if !ok || !slices.Contains(capabilities, any("push")) {
		return duoError("no_push_capability")
	}
	return nil
}

func (c *duoAuthClient) Push(ctx context.Context, pushType, pushInfo string) (string, error) {
	reply, err := c.call(ctx, http.MethodPost, "/auth/v2/auth", map[string]string{
		"username": c.config.Username, "factor": "push", "device": c.config.Device,
		"async": "1", "type": pushType, "pushinfo": pushInfo,
	})
	if err != nil {
		return "", err
	}
	txid, ok := reply["txid"].(string)
	if !ok || !duoTxidPattern.MatchString(txid) {
		return "", duoError("transaction_missing")
	}
	return txid, nil
}

// Status：只有 allow + allow 算批准；bypass 是后台免验证，不是她点的。
func (c *duoAuthClient) Status(ctx context.Context, txid string) (duoDecision, error) {
	reply, err := c.call(ctx, http.MethodGet, "/auth/v2/auth_status", map[string]string{"txid": txid})
	if err != nil {
		return duoUnknown, err
	}
	switch reply["result"] {
	case "allow":
		if reply["status"] == "allow" {
			return duoApproved, nil
		}
		return duoDenied, nil
	case "deny":
		return duoDenied, nil
	case "waiting":
		return duoWaiting, nil
	}
	return duoUnknown, duoError("provider_format")
}
