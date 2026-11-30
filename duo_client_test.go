package main

// T16：Duo v5 签名与总钥匙生产实现（flywheel scripts/keys-broker/master_key_http.py）一致。
// 期望值由 Python 实现对同样的输入算出。

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const vectorDate = "Mon, 01 Jan 2024 00:00:00 -0000"

func TestDuoSignatureMatchesTheProductionImplementation(t *testing.T) {
	const host, skey = "api-test.duosecurity.com", "test-only-not-a-production-secret"
	for _, vector := range []struct {
		method, path      string
		params            map[string]string
		body, query, want string
	}{
		{"POST", "/auth/v2/preauth", map[string]string{"username": "ci-admin", "ipaddr": "203.0.113.10"},
			`{"ipaddr":"203.0.113.10","username":"ci-admin"}`, "",
			"f391643f5269cb18b98da8cca88248c371a01fe2a95bb13c4629720ffda9e111c7494c131b7843951cc2aaee8c5db22d2c8181046f3a5f10c75299ac4a8bc1ec"},
		{"GET", "/auth/v2/auth_status", map[string]string{"txid": "tx-owned"}, "", "txid=tx-owned",
			"5d4164ede84974c3bd3ddbb71b3ecbcfecf56e0e3b06d04ad3a58f77a90c63239ca3af27808b6e3b4344f68a679b60b383a366557e382b3e4dfa90a71205fa09"},
		{"POST", "/auth/v2/auth", map[string]string{"username": "ci-admin", "factor": "push", "type": "小红书评论", "pushinfo": "a=%E4%B8%AD+b&c=<&>"},
			`{"factor":"push","pushinfo":"a=%E4%B8%AD+b&c=<&>","type":"\u5c0f\u7ea2\u4e66\u8bc4\u8bba","username":"ci-admin"}`, "",
			"655de2ea88eb400f92ccdcba00ef95823e9a279a2df1d4bb76c488460ecd4363204dd36151f9c1e3c45d3de5cc461ad5a94123c5624da828f1e43cb210a7fc83"},
	} {
		body, query, digest := duoSign(vector.method, host, vector.path, vector.params, vectorDate, skey)
		if string(body) != vector.body || query != vector.query || digest != vector.want {
			t.Errorf("%s %s: body %s query %q\ndigest %s\nwant   %s", vector.method, vector.path, body, query, digest, vector.want)
		}
	}
	// Duo 官方公开向量：POST 体的 SHA-512（canonical 第 6 行）。
	canonical, _, _ := duoCanonical("POST", "api-xxxxxxxx.duosecurity.com", "/auth/v2/auth",
		map[string]string{"device": "auto", "factor": "push", "hostname": "wks01", "ipaddr": "10.2.3.4", "username": "narroway"},
		"Tue, 21 Aug 2012 17:29:18 -0000")
	const want = "571f07f529b16c2a50431be8c053931512b79ce8df80652830d8f8fd9244a5d56559dc1faa55e0bef19f4156f457dd75903fd21422f6ce8acfbd9ce031638aeb"
	if lines := strings.Split(canonical, "\n"); len(lines) != 7 || lines[5] != want {
		t.Errorf("canonical = %q", canonical)
	}
	if got := duoDate(time.Unix(1704067200, 0)); got != vectorDate {
		t.Errorf("date = %q, want %q", got, vectorDate)
	}
}

func duoTestClient(server *httptest.Server) *duoAuthClient {
	return newDuoAuthClient(duoConfig{
		APIHost: server.Listener.Addr().String(), IKey: "DIABCDEFGHIJKLMNOPQR",
		SKey: strings.Repeat("k", 40), Username: "u", Device: "DPABCDEFGHIJKLMNOPQR",
	}, server.Client())
}

func TestDuoClientHonorsDeadlinesAndNeverRetries(t *testing.T) {
	var hits atomic.Int32
	release := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); server.Close() })
	client := duoTestClient(server)

	for name, call := range map[string]func(context.Context) error{
		"preauth": client.Preauth,
		"auth": func(ctx context.Context) error {
			_, err := client.Push(ctx, "t", "a=b")
			return err
		},
		"auth_status": func(ctx context.Context) error {
			_, err := client.Status(ctx, "tx-1")
			return err
		},
	} {
		before := hits.Load()
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		started := time.Now()
		err := call(ctx)
		cancel()
		if err == nil || time.Since(started) > 3*time.Second || hits.Load() != before+1 {
			t.Errorf("%s: err %v after %s, requests %d", name, err, time.Since(started), hits.Load()-before)
		}
	}
}

func TestDuoClientTreatsBadRepliesAsErrorsWithoutEchoingThem(t *testing.T) {
	var reply atomic.Value
	var hits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		next := reply.Load().(struct {
			status int
			body   string
		})
		if next.status == http.StatusFound {
			w.Header().Set("Location", "https://example.invalid/elsewhere")
		}
		w.WriteHeader(next.status)
		_, _ = io.WriteString(w, next.body)
	}))
	t.Cleanup(server.Close)
	client := duoTestClient(server)

	for _, next := range []struct {
		status int
		body   string
	}{
		{http.StatusTooManyRequests, `{"stat":"FAIL","code":42901,"message":"private-provider-text"}`},
		{http.StatusOK, `{"stat":"FAIL","message":"private-provider-text"}`},
		{http.StatusOK, `private-provider-text`},
		{http.StatusOK, `{"stat":"OK","response":"private-provider-text"}`},
		{http.StatusFound, ``},
	} {
		reply.Store(next)
		before := hits.Load()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := client.Push(ctx, "t", "a=b")
		cancel()
		if err == nil || strings.Contains(err.Error(), "private-provider-text") || hits.Load() != before+1 {
			t.Errorf("%d %s: err = %v, requests %d", next.status, next.body, err, hits.Load()-before)
		}
	}
}

func TestDuoClientStatusDecisions(t *testing.T) {
	var body atomic.Value
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body.Load().(string))
	}))
	t.Cleanup(server.Close)
	client := duoTestClient(server)
	for response, want := range map[string]duoDecision{
		`{"result":"allow","status":"allow"}`:     duoApproved,
		`{"result":"allow","status":"bypass"}`:    duoDenied,
		`{"result":"allow","status":"other"}`:     duoDenied,
		`{"result":"deny","status":"deny"}`:       duoDenied,
		`{"result":"deny","status":"timeout"}`:    duoDenied,
		`{"result":"waiting","status":"pushed"}`:  duoWaiting,
		`{"result":"surprise","status":"pushed"}`: duoUnknown,
		`{}`: duoUnknown,
	} {
		body.Store(`{"stat":"OK","response":` + response + `}`)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		got, err := client.Status(ctx, "tx-1")
		cancel()
		if (want == duoUnknown) != (err != nil) || (err == nil && got != want) {
			t.Errorf("%s: decision %v err %v", response, got, err)
		}
	}
}
