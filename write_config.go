package main

// FLY-6437：Duo 配置文件在启动时读一次。
// 格式校验限定了去向：签名只发给 Duo 域名，写记录只发给本机 Bridge。错误信息不带任何字段值。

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

var (
	duoHostPattern         = regexp.MustCompile(`^api-[a-z0-9]+\.duosecurity\.com$`)
	duoIKeyPattern         = regexp.MustCompile(`^DI[A-Z0-9]{18}$`)
	duoSKeyPattern         = regexp.MustCompile(`^[A-Za-z0-9]{40}$`)
	duoUsernamePattern     = regexp.MustCompile(`^[A-Za-z0-9@._+-]{1,128}$`)
	duoDevicePattern       = regexp.MustCompile(`^DP[A-Z0-9]{18}$`)
	recordBridgeURLPattern = regexp.MustCompile(`^http://127\.0\.0\.1:[1-9][0-9]{0,4}$`)
	recordTokenPattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	issuePattern           = regexp.MustCompile(`^[A-Z][A-Z0-9]{0,9}-[1-9][0-9]{0,8}$`)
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

const (
	defaultWindowMinutes int64 = 60
	// 窗口分钟数只要求能用 time.Duration 表示（约 292 年）。
	maxWindowMinutes = int64(math.MaxInt64 / int64(time.Minute))
)

func validWindowMinutes(minutes int64) bool {
	return minutes >= 1 && minutes <= maxWindowMinutes
}
