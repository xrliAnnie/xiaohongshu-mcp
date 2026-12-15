package main

import "testing"

func TestIsPlatformLimit(t *testing.T) {
	cases := []struct {
		name   string
		status int
		url    string
		base   string
		want   bool
	}{
		{"461 来自 rednote 的 API 子域", 461, "https://webapi.rednote.com/api/sns/web/v1/feed", "https://www.rednote.com", true},
		{"Rednote 站点的 API 也可能在 xiaohongshu 域", 461, "https://edith.xiaohongshu.com/api/sns/web/v1/feed", "https://www.rednote.com", true},
		{"429 同属限流", 429, "https://www.xiaohongshu.com/search_result", "https://www.xiaohongshu.com", true},
		{"本地假服务", 461, "http://127.0.0.1:5555/explore", "http://127.0.0.1:5555", true},
		{"200 不算", 200, "https://www.rednote.com/explore", "https://www.rednote.com", false},
		{"404 不算", 404, "https://www.rednote.com/explore", "https://www.rednote.com", false},
		{"500 不算", 500, "https://www.rednote.com/explore", "https://www.rednote.com", false},
		{"第三方域的 429 不算", 429, "https://sensors.example.com/track", "https://www.rednote.com", false},
		{"后缀相似的域不算", 461, "https://evilrednote.com/x", "https://www.rednote.com", false},
		{"URL 解析失败不算", 461, "://bad", "https://www.rednote.com", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isPlatformLimit(c.status, c.url, c.base); got != c.want {
				t.Fatalf("isPlatformLimit(%d, %q, %q) = %v，want %v", c.status, c.url, c.base, got, c.want)
			}
		})
	}
}
