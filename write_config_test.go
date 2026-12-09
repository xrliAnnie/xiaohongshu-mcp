package main

// T15：duo.json / write-log.json 的格式校验（边界输入）。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTempFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadDuoConfig(t *testing.T) {
	fields := map[string]string{
		"api_host": "api-0a1b2c3d.duosecurity.com",
		"ikey":     "DI" + strings.Repeat("A", 18),
		"skey":     strings.Repeat("Ab1", 13) + "z",
		"username": "founder@example.com",
		"device":   "DP" + strings.Repeat("9", 18),
	}
	render := func(change func(map[string]string)) string {
		copied := map[string]string{}
		for k, v := range fields {
			copied[k] = v
		}
		change(copied)
		parts := []string{}
		for k, v := range copied {
			parts = append(parts, `"`+k+`":"`+v+`"`)
		}
		return "{" + strings.Join(parts, ",") + "}"
	}
	config, err := loadDuoConfig(writeTempFile(t, render(func(map[string]string) {})))
	if err != nil || config.APIHost != fields["api_host"] || config.SKey != fields["skey"] || config.Device != fields["device"] {
		t.Fatalf("valid config: %v", err)
	}
	bad := []string{
		render(func(m map[string]string) { m["api_host"] = "api-1.duosecurity.com.evil.example" }),
		render(func(m map[string]string) { m["api_host"] = "evil.example" }),
		render(func(m map[string]string) { m["ikey"] = "DI123" }),
		render(func(m map[string]string) { m["skey"] = strings.Repeat("a", 39) }),
		render(func(m map[string]string) { m["username"] = "a b" }),
		render(func(m map[string]string) { m["device"] = "auto" }),
		render(func(m map[string]string) { delete(m, "device") }),
		render(func(m map[string]string) { m["extra"] = "1" }),
		render(func(map[string]string) {}) + "{}",
		`[]`, `{`, ``,
	}
	for _, content := range bad {
		_, err := loadDuoConfig(writeTempFile(t, content))
		if err == nil {
			t.Errorf("accepted %q", content)
		} else if strings.Contains(err.Error(), fields["skey"]) {
			t.Errorf("error echoes the secret: %v", err)
		}
	}
	if _, err := loadDuoConfig(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Error("accepted a missing file")
	}
}

func TestRecordBridgeURLPattern(t *testing.T) {
	if !recordBridgeURLPattern.MatchString("http://127.0.0.1:9876") {
		t.Fatal("loopback address rejected")
	}
	for _, value := range []string{"", "https://127.0.0.1:9876", "http://localhost:9876", "http://127.0.0.1:09876", "http://127.0.0.1:9876/path", "http://127.0.0.1:9876@other"} {
		if recordBridgeURLPattern.MatchString(value) {
			t.Errorf("accepted %q", value)
		}
	}
}

func TestValidWindowMinutes(t *testing.T) {
	for minutes, want := range map[int64]bool{0: false, -5: false, 1: true, 60: true, 153722867: true, 153722868: false} {
		if got := validWindowMinutes(minutes); got != want {
			t.Errorf("validWindowMinutes(%d) = %v", minutes, got)
		}
	}
}
