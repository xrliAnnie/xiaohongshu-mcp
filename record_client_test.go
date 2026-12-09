package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sirupsen/logrus"
	"net/http"
	"slices"
	"testing"
)

func TestIssueRecordAdmissionFLY7338(t *testing.T) {
	t.Run("all write schemas require issue", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		c := r.client(t.Context())
		tools, err := c.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range tools.Tools {
			if !slices.Contains(writeTools, tool.Name) {
				continue
			}
			data, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			var schema struct{ Required []string }
			if err := json.Unmarshal(data, &schema); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(schema.Required, "issue") {
				t.Errorf("%s requires %v, want issue", tool.Name, schema.Required)
			}
		}
	})
	t.Run("missing issue rejects open before Duo", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		reply := r.window(http.MethodPost, "/write-window/open", "{}")
		if reply.Status != http.StatusBadRequest || r.duo.requests() != 0 {
			t.Fatalf("open without issue: %+v, Duo calls %d", reply, r.duo.requests())
		}
	})
	t.Run("all tools reject missing and invalid issues before external work", func(t *testing.T) {
		r := newRig(t, rigOptions{perAction: true})
		c := r.client(testContext(t))
		for _, call := range everyWriteCall(r) {
			for _, invalid := range []string{"", "TIDE-0"} {
				if invalid != "" {
					call.args["issue"] = invalid
				}
				res, err := c.CallTool(t.Context(), &mcp.CallToolParams{Name: call.name, Arguments: call.args})
				if err == nil && !res.IsError {
					t.Errorf("%s accepted issue %q", call.name, invalid)
				}
			}
		}
		if len(r.bridge.checks) != 0 || r.duo.requests() != 0 || len(r.writes.calls()) != 0 {
			t.Fatal("invalid input reached a downstream boundary")
		}
	})
	t.Run("Bridge denial stops both write paths before staging or pushing", func(t *testing.T) {
		for _, perAction := range []bool{false, true} {
			t.Run(fmt.Sprint(perAction), func(t *testing.T) {
				staged := false
				r := newRig(t, rigOptions{perAction: perAction, wrapMedia: func(inner mediaStager) mediaStager {
					return &hookedMedia{mediaStager: inner, after: func() { staged = true }}
				}})
				if !perAction {
					r.openWindow("")
				}
				pushes := r.duo.requests()
				c := r.client(testContext(t))
				for _, problem := range []recordProblem{"not_ariel_issue", "thread_not_found", "thread_ambiguous", "thread_not_ariel", "linear_unavailable"} {
					r.bridge.configure(func() {
						r.bridge.check = func(string, int) (int, recordProblem) { return http.StatusUnprocessableEntity, problem }
					})
					if reply := r.call(c, "post_comment_to_feed", comment("甲")); !reply.IsError || !strings.Contains(reply.Text, problem.message()) {
						t.Errorf("%s: %+v", problem, reply)
					}
				}
				if staged || r.duo.requests() != pushes || len(r.writes.calls()) != 0 {
					t.Fatal("failed preflight reached staging, Duo or executor")
				}
			})
		}
	})
}

func TestIssueRecordRecheckFLY7338(t *testing.T) {
	t.Run("window either closes or loses eligibility during final check", func(t *testing.T) {
		for _, revoke := range []bool{true, false} {
			t.Run(fmt.Sprint(revoke), func(t *testing.T) {
				r := newRig(t, rigOptions{})
				r.openWindow("")
				r.bridge.configure(func() {
					r.bridge.check = func(_ string, n int) (int, recordProblem) {
						if n == 4 {
							if revoke {
								return http.StatusUnprocessableEntity, "not_ariel_issue"
							}
							r.closeRequest("")
						}
						return http.StatusOK, ""
					}
				})
				image, _ := r.inboxFile("staged.jpg", "media")
				reply := r.call(r.client(testContext(t)), "publish_content", publishArgs(image))
				want := "准备期间写窗口关了"
				if revoke {
					want = "这张单现在不能记了"
				}
				if !reply.IsError || !strings.Contains(reply.Text, want) || len(r.writes.calls()) != 0 {
					t.Fatalf("write after second check: %+v", reply)
				}
				if paths, err := os.ReadDir(filepath.Join(r.home, "media")); err != nil || len(paths) != 0 {
					t.Fatalf("media left behind: %v, %v", paths, err)
				}
			})
		}
	})
	t.Run("a window that closes during the freeze-path recheck falls back to Duo", func(t *testing.T) {
		hooked := &hookedMedia{}
		r := newRig(t, rigOptions{perAction: true, wrapMedia: func(inner mediaStager) mediaStager {
			hooked.mediaStager = inner
			return hooked
		}})
		opened := make(chan struct{})
		hooked.after = func() {
			r.openWindow("")
			close(opened)
		}
		r.bridge.configure(func() {
			r.bridge.check = func(_ string, n int) (int, recordProblem) {
				if n == 4 {
					r.closeRequest("")
				}
				return http.StatusOK, ""
			}
		})
		done := r.callAsync(r.client(testContext(t)), "post_comment_to_feed", comment("甲"))
		select {
		case <-opened:
		case <-time.After(5 * time.Second):
			t.Fatal("window did not open during staging")
		}
		if push := r.duo.waitPush(); push.Type != "小红书评论" || len(r.writes.calls()) != 0 {
			t.Fatalf("write escaped Duo: %+v", push)
		}
		r.duo.approve()
		if reply := waitReply(t, done); reply.IsError || len(r.writes.calls()) != 1 {
			t.Fatalf("approved result: %+v", reply)
		}
		r.bridge.mu.Lock()
		defer r.bridge.mu.Unlock()
		if len(r.bridge.checks) != 5 {
			t.Errorf("checks = %v, want post-approval check", r.bridge.checks)
		}
	})
	t.Run("approval cannot execute after issue revocation", func(t *testing.T) {
		r := newRig(t, rigOptions{perAction: true})
		c := r.client(testContext(t))
		image, _ := r.inboxFile("approved.jpg", "media")
		done := r.callAsync(c, "publish_content", publishArgs(image))
		r.duo.waitPush()
		r.bridge.configure(func() {
			r.bridge.check = func(string, int) (int, recordProblem) { return http.StatusUnauthorized, "unauthorized" }
		})
		r.duo.approve()
		if reply := waitReply(t, done); !reply.IsError || !strings.Contains(reply.Text, "这张单现在不能记了") {
			t.Errorf("reply after revocation: %+v", reply)
		}
		if status := r.status(); status.State != "closed" || status.CooldownUntil != nil ||
			len(r.writes.calls()) != 0 || len(r.bridge.messages()) != 0 {
			t.Fatalf("unexpected side effects after revocation: %+v", status)
		}
		if paths, err := os.ReadDir(filepath.Join(r.home, "media")); err != nil || len(paths) != 0 {
			t.Fatalf("media left behind: %v, %v", paths, err)
		}
	})
	t.Run("open preflight classifies failures and approved open still rechecks", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		for _, tc := range []struct {
			code           recordProblem
			upstream, want int
		}{
			{"not_ariel_issue", http.StatusUnprocessableEntity, http.StatusUnprocessableEntity},
			{"unauthorized", http.StatusUnauthorized, http.StatusServiceUnavailable},
		} {
			r.bridge.configure(func() {
				r.bridge.check = func(string, int) (int, recordProblem) { return tc.upstream, tc.code }
			})
			if reply := r.openRequest(""); reply.Status != tc.want || r.duo.requests() != 0 {
				t.Fatalf("open preflight: %+v", reply)
			}
		}
		r.bridge.configure(func() { r.bridge.check = nil })
		if reply := r.openRequest(""); reply.Status != http.StatusAccepted {
			t.Fatalf("open with a valid issue: %+v", reply)
		}
		r.duo.waitPush()
		r.bridge.configure(func() {
			r.bridge.check = func(string, int) (int, recordProblem) { return http.StatusUnprocessableEntity, "not_ariel_issue" }
		})
		r.duo.approve()
		r.waitIdle()
		if status := r.status(); status.State != "closed" || status.CooldownUntil != nil || len(r.bridge.messages()) != 0 {
			t.Fatalf("window opened after revocation: %+v", status)
		}
		r.restart()
		r.bridge.configure(func() { r.bridge.check = nil })
		if reply := r.openRequest(""); reply.Status != http.StatusAccepted {
			t.Fatalf("revoked open left a restart hold: %+v", reply)
		}
		r.duo.waitPush()
		r.duo.approve()
		r.waitState("open")
	})
	t.Run("close during the approval recheck keeps the open pending and cancels it", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		r.bridge.configure(func() {
			r.bridge.check = func(issue string, n int) (int, recordProblem) {
				if n == 2 {
					if pending := r.openRequest(""); pending.Status != http.StatusConflict {
						t.Errorf("open during recheck: %+v", pending)
					}
					if closed := r.closeRequest(`{"issue":"TIDE-99"}`); !closed.Cancelled {
						t.Errorf("close during recheck: %+v", closed)
					}
				}
				return http.StatusOK, ""
			}
		})
		r.openRequest("")
		r.duo.waitPush()
		r.duo.approve()
		r.waitIdle()
		if r.status().State != "closed" || len(r.bridge.messages()) != 0 {
			t.Fatal("pending open escaped cancellation")
		}
	})
	t.Run("write targets its own issue and window records use the opening issue and id", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		_, fields := r.openWindow("").fields(t)
		args := comment("甲")
		args["issue"] = "TIDE-44"
		if reply := r.call(r.client(testContext(t)), "post_comment_to_feed", args); reply.IsError {
			t.Fatalf("write on second issue: %+v", reply)
		}
		r.closeRequest(`{"issue":"TIDE-99"}`)
		_, second := r.openWindow("").fields(t)
		r.clock.Advance(time.Hour)
		eventually(t, "window expiry record", func() bool { return len(r.bridge.messages()) == 5 })
		r.bridge.mu.Lock()
		defer r.bridge.mu.Unlock()
		if !reflect.DeepEqual(r.bridge.issues, []string{testIssue, "TIDE-44", testIssue, testIssue, testIssue}) ||
			!reflect.DeepEqual(r.bridge.checks, []string{testIssue, testIssue, "TIDE-44", "TIDE-44", testIssue, testIssue}) {
			t.Fatalf("targets = %v, checks = %v", r.bridge.issues, r.bridge.checks)
		}
		for i, suffix := range []string{"已打开", "还剩", "已提前关闭", "已打开", "已关闭（到期）"} {
			id := fields["请求"]
			if i >= 3 {
				id = second["请求"]
			}
			if !strings.Contains(r.bridge.got[i], "写窗口 "+id+" "+suffix) {
				t.Errorf("record %d = %q", i, r.bridge.got[i])
			}
		}
	})
}

func TestIssueRecordClientFLY7338(t *testing.T) {
	t.Run("configured address reads exactly once and errors never print the secret", func(t *testing.T) {
		var log strings.Builder
		previous := logrus.StandardLogger().Out
		logrus.SetOutput(&log)
		t.Cleanup(func() { logrus.SetOutput(previous) })
		calls := 0
		read := func(cmd *exec.Cmd) ([]byte, error) {
			calls++
			want := []string{"/usr/bin/security", "find-generic-password", "-s", "flywheel-xhs-record", "-a", "bridge-token", "-w"}
			if !slices.Equal(cmd.Args, want) {
				t.Errorf("Keychain command differs from registered entry")
			}
			return []byte(testRecordToken + "\n"), nil
		}
		for _, addr := range []string{"", "https://127.0.0.1:9876", "http://example.invalid:9876"} {
			if loadRecordClient(addr, read) != nil || calls != 0 {
				t.Fatal("invalid config accessed Keychain")
			}
		}
		addr := "http://127.0.0.1:9876"
		if client := loadRecordClient(addr, read); client == nil || calls != 1 {
			t.Fatal("valid config did not load exactly once")
		}
		for _, bad := range []func(*exec.Cmd) ([]byte, error){
			func(*exec.Cmd) ([]byte, error) { return []byte(testRecordToken), errors.New(testRecordToken) },
			func(*exec.Cmd) ([]byte, error) { return nil, context.DeadlineExceeded },
			func(*exec.Cmd) ([]byte, error) { return []byte(testRecordToken + "\n\n"), nil },
		} {
			if loadRecordClient(addr, bad) != nil {
				t.Fatal("malformed or unavailable Keychain token accepted")
			}
		}
		if strings.Contains(log.String(), testRecordToken) {
			t.Fatal("Keychain token reached the log")
		}
	})
	t.Run("redirect is refused and untrusted response text is discarded", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("issue") {
			case "TIDE-12":
				http.Redirect(w, r, "/unexpected", http.StatusFound)
			case "TIDE-13":
				w.WriteHeader(http.StatusUnprocessableEntity)
				fmt.Fprintf(w, `{"error":"not_ariel_issue","secret":%q}`, testRecordToken)
			case "TIDE-14":
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprintf(w, `{"error":%q}`, testRecordToken)
			default:
				t.Error("HTTP client followed redirect")
				w.WriteHeader(http.StatusBadRequest)
			}
		}))
		defer server.Close()
		client := newRecordClient(server.URL, testRecordToken, nil)
		for issue, expected := range map[string]recordProblem{"TIDE-12": "HTTP 302", "TIDE-13": "not_ariel_issue", "TIDE-14": "HTTP 503"} {
			if got := client.Check(t.Context(), issue); got != expected {
				t.Errorf("issue %s returned %s, want %s", issue, got, expected)
			}
		}
	})
	t.Run("network and deadline errors are classified and body reading is bounded", func(t *testing.T) {
		for _, tc := range []struct {
			err  error
			want recordProblem
		}{
			{errors.New(testRecordToken), "bridge_network"},
			{context.DeadlineExceeded, "bridge_timeout"},
		} {
			client := newRecordClient("http://127.0.0.1:9876", testRecordToken, &http.Client{
				Transport: recordRoundTrip(func(*http.Request) (*http.Response, error) { return nil, tc.err }),
			})
			if got := client.Check(t.Context(), testIssue); got != tc.want {
				t.Errorf("transport error -> %s, want %s", got, tc.want)
			}
		}
		body := strings.NewReader(strings.Repeat("x", 2*recordBodyLimit))
		client := newRecordClient("http://127.0.0.1:9876", testRecordToken, &http.Client{
			Transport: recordRoundTrip(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(body)}, nil
			}),
		})
		if got := client.Check(t.Context(), testIssue); got != "HTTP 503" || body.Len() != recordBodyLimit {
			t.Fatalf("problem = %s, remaining body = %d", got, body.Len())
		}
	})
	t.Run("UTF-16 truncation preserves attribution and issue affects digest", func(t *testing.T) {
		spec := writeSpec{Issue: testIssue, Tool: toolReplyComment, FeedID: strings.Repeat("a", 2200), CommentID: strings.Repeat("a", 1200), Text: strings.Repeat("😀", 50)}
		at := time.Date(2026, 12, 9, 15, 4, 0, 0, time.Local)
		line := recordLine(at, spec, "服务返回：成功", "写窗口 abc 还剩 1 分钟")
		if !utf8.ValidString(line) || utf16Length(line) > maxRecordUnits ||
			!strings.HasPrefix(line, "回复评论 · 12-09 15:04") || !strings.HasSuffix(line, "… · 服务返回：成功 · 写窗口 abc 还剩 1 分钟") {
			t.Fatalf("record units %d, missing prefix or suffix", utf16Length(line))
		}
		before := spec.digest(nil)
		spec.Issue = "TIDE-44"
		if before == spec.digest(nil) {
			t.Fatal("fingerprint omitted the issue")
		}
	})
}

type recordRoundTrip func(*http.Request) (*http.Response, error)

func (f recordRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
