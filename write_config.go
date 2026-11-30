package main

// FLY-6437：服务用户目录里的两个配置文件，启动时读一次。
// 格式校验限定了去向：签名只发给 Duo 域名，记录只发给 Discord。错误信息不带任何字段值。

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"regexp"
	"time"

	"github.com/pkg/errors"
)

type duoConfig struct {
	APIHost  string `json:"api_host"`
	IKey     string `json:"ikey"`
	SKey     string `json:"skey"`
	Username string `json:"username"`
	Device   string `json:"device"`
}

type writeLogConfig struct {
	WebhookURL string `json:"webhook_url"`
	ThreadID   string `json:"thread_id"`
}

var (
	duoHostPattern     = regexp.MustCompile(`^api-[a-z0-9]+\.duosecurity\.com$`)
	duoIKeyPattern     = regexp.MustCompile(`^DI[A-Z0-9]{18}$`)
	duoSKeyPattern     = regexp.MustCompile(`^[A-Za-z0-9]{40}$`)
	duoUsernamePattern = regexp.MustCompile(`^[A-Za-z0-9@._+-]{1,128}$`)
	duoDevicePattern   = regexp.MustCompile(`^DP[A-Z0-9]{18}$`)
	webhookPattern     = regexp.MustCompile(`^https://discord\.com/api/webhooks/[0-9]{17,20}/[A-Za-z0-9_-]{60,80}$`)
	snowflakePattern   = regexp.MustCompile(`^[0-9]{17,20}$`)
)

// readStrictJSON 读一个只含已知键的 JSON 对象。
func readStrictJSON(path string, target any) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("config file is missing")
	}
	if err != nil {
		return errors.New("config file is unreadable")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return errors.New("config file is not a JSON object with only the expected string fields")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("config file has trailing content")
	}
	return nil
}

func loadDuoConfig(path string) (*duoConfig, error) {
	var config duoConfig
	if err := readStrictJSON(path, &config); err != nil {
		return nil, err
	}
	for _, check := range []struct {
		field   string
		pattern *regexp.Regexp
		value   string
	}{
		{"api_host", duoHostPattern, config.APIHost},
		{"ikey", duoIKeyPattern, config.IKey},
		{"skey", duoSKeyPattern, config.SKey},
		{"username", duoUsernamePattern, config.Username},
		{"device", duoDevicePattern, config.Device},
	} {
		if !check.pattern.MatchString(check.value) {
			return nil, errors.Errorf("field %s has the wrong format", check.field)
		}
	}
	return &config, nil
}

func loadWriteLogConfig(path string) (*writeLogConfig, error) {
	var config writeLogConfig
	if err := readStrictJSON(path, &config); err != nil {
		return nil, err
	}
	if !webhookPattern.MatchString(config.WebhookURL) {
		return nil, errors.New("field webhook_url has the wrong format")
	}
	if !snowflakePattern.MatchString(config.ThreadID) {
		return nil, errors.New("field thread_id has the wrong format")
	}
	return &config, nil
}

const (
	defaultWindowMinutes int64 = 60
	// 窗口分钟数只要求能用 time.Duration 表示（约 292 年）。
	maxWindowMinutes = int64(math.MaxInt64 / int64(time.Minute))
)

func validWindowMinutes(minutes int64) bool {
	return minutes >= 1 && minutes <= maxWindowMinutes
}
