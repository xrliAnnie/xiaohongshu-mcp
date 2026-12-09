package main

// 写功能测试的公共假件：假时钟、按 v5 验签的假 Duo、假 webhook、假执行器。
// 不连真账号、不起浏览器、不连外网。

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	testFeedID    = "66f0a1b2000000001e03c4d5"
	testXsecToken = "test-xsec-token"
)

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// ---- 假时钟 ----

type fakeTimer struct {
	at   time.Time
	f    func()
	done bool
}

type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

// 起点用真实时间：请求的截止时刻要落在真实时间的将来。
func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Now().Round(0).Truncate(time.Millisecond)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	timer := &fakeTimer{at: c.now.Add(d), f: f}
	if d <= 0 {
		timer.done = true
		go f()
	} else {
		c.timers = append(c.timers, timer)
	}
	c.mu.Unlock()
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		if timer.done {
			return false
		}
		timer.done = true
		return true
	}
}

// Advance 按到期顺序同步触发定时器。
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	target := c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var next *fakeTimer
		for _, timer := range c.timers {
			if !timer.done && !timer.at.After(target) && (next == nil || timer.at.Before(next.at)) {
				next = timer
			}
		}
		if next == nil {
			c.now = target
			c.mu.Unlock()
			return
		}
		next.done = true
		if next.at.After(c.now) {
			c.now = next.at
		}
		c.mu.Unlock()
		next.f()
	}
}

// hasTimerWithin 用来等被测代码挂上它的定时器。
func (c *fakeClock) hasTimerWithin(d time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, timer := range c.timers {
		if !timer.done && !timer.at.After(c.now.Add(d)) {
			return true
		}
	}
	return false
}

// ---- 假 Duo ----

type fakePush struct {
	Type, PushInfo string
}

// fields 保留推送里的顺序。
func (p fakePush) fields(t *testing.T) (keys []string, values map[string]string) {
	t.Helper()
	values = map[string]string{}
	for _, pair := range strings.Split(p.PushInfo, "&") {
		k, v, _ := strings.Cut(pair, "=")
		key, err1 := url.QueryUnescape(k)
		value, err2 := url.QueryUnescape(v)
		if err1 != nil || err2 != nil {
			t.Fatalf("bad pushinfo pair %q", pair)
		}
		keys = append(keys, key)
		values[key] = value
	}
	return keys, values
}

type duoReply struct{ result, status string }

type fakeDuo struct {
	t      *testing.T
	server *httptest.Server
	config duoConfig

	mu            sync.Mutex
	preauthStatus int
	preauthBody   map[string]any
	authStatus    int
	authDrop      bool
	alwaysWaiting bool
	counts        map[string]int

	replies chan duoReply
	pushed  chan fakePush
}

func newFakeDuo(t *testing.T) *fakeDuo {
	t.Helper()
	d := &fakeDuo{
		t: t,
		config: duoConfig{
			IKey:     "DIABCDEFGHIJKLMNOPQR",
			SKey:     strings.Repeat("s", 40),
			Username: "founder",
			Device:   "DPABCDEFGHIJKLMNOPQR",
		},
		preauthStatus: http.StatusOK,
		authStatus:    http.StatusOK,
		counts:        map[string]int{},
		replies:       make(chan duoReply, 16),
		pushed:        make(chan fakePush, 64),
	}
	d.preauthBody = map[string]any{"result": "auth", "devices": []any{
		map[string]any{"device": d.config.Device, "capabilities": []any{"push", "sms"}},
		map[string]any{"device": "DPZZZZZZZZZZZZZZZZZZ", "capabilities": []any{"push"}},
	}}
	d.server = httptest.NewTLSServer(http.HandlerFunc(d.serve))
	t.Cleanup(func() { d.server.CloseClientConnections(); d.server.Close() })
	d.config.APIHost = d.server.Listener.Addr().String()
	return d
}

func (d *fakeDuo) client(transport http.RoundTripper) *duoAuthClient {
	httpClient := d.server.Client()
	if transport != nil {
		httpClient = &http.Client{Transport: transport}
	}
	return newDuoAuthClient(d.config, httpClient)
}

func (d *fakeDuo) count(path string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.counts[path]
}

func (d *fakeDuo) requests() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	total := 0
	for _, n := range d.counts {
		total += n
	}
	return total
}

func (d *fakeDuo) configure(change func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	change()
}

func (d *fakeDuo) approve()                    { d.replies <- duoReply{"allow", "allow"} }
func (d *fakeDuo) reply(result, status string) { d.replies <- duoReply{result, status} }

func (d *fakeDuo) waitPush() fakePush {
	d.t.Helper()
	select {
	case push := <-d.pushed:
		return push
	case <-time.After(5 * time.Second):
		d.t.Fatal("no Duo push arrived")
		return fakePush{}
	}
}

// 独立按 Duo v5 重算签名，不调用被测代码。
func (d *fakeDuo) validSignature(r *http.Request, body []byte) bool {
	user, digest, ok := r.BasicAuth()
	if !ok || user != d.config.IKey {
		return false
	}
	query := ""
	if r.Method == http.MethodGet {
		keys := make([]string, 0, len(r.URL.Query()))
		for key := range r.URL.Query() {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		parts := []string{}
		for _, key := range keys {
			escape := func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }
			parts = append(parts, escape(key)+"="+escape(r.URL.Query().Get(key)))
		}
		query = strings.Join(parts, "&")
		if query != r.URL.RawQuery {
			return false
		}
	}
	hexSum := func(data []byte) string { sum := sha512.Sum512(data); return hex.EncodeToString(sum[:]) }
	canonical := strings.Join([]string{r.Header.Get("Date"), r.Method, r.Host, r.URL.Path, query, hexSum(body), hexSum(nil)}, "\n")
	mac := hmac.New(sha512.New, []byte(d.config.SKey))
	mac.Write([]byte(canonical))
	want := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(want), []byte(digest))
}

func (d *fakeDuo) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	respond := func(status int, response any) {
		w.WriteHeader(status)
		stat := "OK"
		if status != http.StatusOK {
			stat = "FAIL"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"stat": stat, "response": response})
	}
	if !d.validSignature(r, body) {
		d.t.Errorf("fake duo: bad v5 signature for %s", r.URL.Path)
		respond(http.StatusUnauthorized, nil)
		return
	}
	var params map[string]string
	if r.Method == http.MethodPost {
		if err := json.Unmarshal(body, &params); err != nil {
			d.t.Errorf("fake duo: body is not a JSON object of strings: %v", err)
		}
	}

	d.mu.Lock()
	d.counts[r.URL.Path]++
	preauthStatus, preauthBody, authStatus, authDrop, waiting := d.preauthStatus, d.preauthBody, d.authStatus, d.authDrop, d.alwaysWaiting
	d.mu.Unlock()

	switch r.URL.Path {
	case "/auth/v2/preauth":
		if params["username"] != d.config.Username {
			d.t.Errorf("preauth username = %q", params["username"])
		}
		respond(preauthStatus, preauthBody)
	case "/auth/v2/auth":
		if params["factor"] != "push" || params["async"] != "1" || params["device"] != d.config.Device || params["username"] != d.config.Username {
			d.t.Errorf("auth params: factor=%q async=%q device=%q", params["factor"], params["async"], params["device"])
		}
		d.pushed <- fakePush{Type: params["type"], PushInfo: params["pushinfo"]}
		if authDrop {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		respond(authStatus, map[string]any{"txid": "tx-1"})
	case "/auth/v2/auth_status":
		if waiting {
			respond(http.StatusOK, map[string]any{"result": "waiting", "status": "pushed"})
			return
		}
		// 像真 Duo 一样长轮询：有结果才回。
		select {
		case reply := <-d.replies:
			respond(http.StatusOK, map[string]any{"result": reply.result, "status": reply.status})
		case <-r.Context().Done():
		}
	default:
		respond(http.StatusNotFound, nil)
	}
}

// deadlineRecorder 记下每条路径请求 context 的截止时刻。
type deadlineRecorder struct {
	next      http.RoundTripper
	mu        sync.Mutex
	deadlines map[string]time.Time
}

func (r *deadlineRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	deadline, _ := req.Context().Deadline()
	r.mu.Lock()
	r.deadlines[req.URL.Path] = deadline
	r.mu.Unlock()
	return r.next.RoundTrip(req)
}

func (r *deadlineRecorder) deadline(path string) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deadlines[path]
}

// ---- 假 webhook ----

const testIssue = "TIDE-12"
const testRecordToken = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type fakeBridge struct {
	server *httptest.Server
	mu     sync.Mutex
	status int
	code   recordProblem
	hang   bool
	got    []string
	issues []string
	checks []string
	check  func(issue string, count int) (int, recordProblem)
}

func newFakeBridge(t *testing.T) *fakeBridge {
	t.Helper()
	b := &fakeBridge{status: http.StatusOK}
	b.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testRecordToken {
			t.Error("wrong fake Bridge authorization")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		status, code := http.StatusOK, recordProblem("")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/xiaohongshu/record-target":
			issue := r.URL.Query().Get("issue")
			b.mu.Lock()
			b.checks = append(b.checks, issue)
			check, count := b.check, len(b.checks)
			b.mu.Unlock()
			if check != nil {
				status, code = check(issue, count)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/xiaohongshu/records":
			var body struct {
				Issue string `json:"issue"`
				Text  string `json:"text"`
			}
			decoder := json.NewDecoder(r.Body)
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&body); err != nil || body.Issue == "" || body.Text == "" {
				t.Errorf("invalid fake Bridge body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			b.mu.Lock()
			b.got = append(b.got, body.Text)
			b.issues = append(b.issues, body.Issue)
			status, code = b.status, b.code
			hang := b.hang
			b.mu.Unlock()
			if hang {
				<-r.Context().Done()
				return
			}
		default:
			t.Errorf("unexpected fake Bridge request: %s %s", r.Method, r.URL.Path)
			status = http.StatusNotFound
		}
		w.WriteHeader(status)
		if code != "" {
			_ = json.NewEncoder(w).Encode(map[string]recordProblem{"error": code})
		}
	}))
	t.Cleanup(b.server.Close)
	return b
}

func (b *fakeBridge) client(timeout time.Duration) *recordClient {
	return newRecordClient(b.server.URL, testRecordToken, &http.Client{Timeout: timeout})
}

func (b *fakeBridge) messages() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.got)
}

func (b *fakeBridge) configure(change func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	change()
}

// ---- 假执行器 ----

type writeCall struct {
	Op                               string
	Publish                          PublishRequest
	Video                            PublishVideoRequest
	FeedID, XsecToken                string
	CommentID, UserID, Content       string
	MediaPaths, MediaSHA, MediaModes []string
}

type fakeWrites struct {
	mu        sync.Mutex
	got       []writeCall
	postID    string
	err       error
	panicWith any
	during    func() // 在“执行中”回调
}

func (f *fakeWrites) record(call writeCall, media []string) error {
	for _, path := range media {
		if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
			call.MediaPaths = append(call.MediaPaths, path)
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		call.MediaPaths = append(call.MediaPaths, path)
		call.MediaSHA = append(call.MediaSHA, hex.EncodeToString(sum[:]))
		call.MediaModes = append(call.MediaModes, info.Mode().Perm().String())
	}
	f.mu.Lock()
	f.got = append(f.got, call)
	err, panicWith, during := f.err, f.panicWith, f.during
	f.mu.Unlock()
	if during != nil {
		during()
	}
	if panicWith != nil {
		panic(panicWith)
	}
	return err
}

func (f *fakeWrites) calls() []writeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.got)
}

func (f *fakeWrites) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeWrites) PublishContent(_ context.Context, req *PublishRequest) (*PublishResponse, error) {
	if err := f.record(writeCall{Op: "publish_content", Publish: *req}, req.Images); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return &PublishResponse{Title: req.Title, Status: "发布完成", PostID: f.postID}, nil
}

func (f *fakeWrites) PublishVideo(_ context.Context, req *PublishVideoRequest) (*PublishVideoResponse, error) {
	if err := f.record(writeCall{Op: "publish_with_video", Video: *req}, []string{req.Video}); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return &PublishVideoResponse{Title: req.Title, Status: "发布完成", PostID: f.postID}, nil
}

func (f *fakeWrites) PostCommentToFeed(_ context.Context, feedID, xsecToken, content string) (*PostCommentResponse, error) {
	err := f.record(writeCall{Op: "post_comment_to_feed", FeedID: feedID, XsecToken: xsecToken, Content: content}, nil)
	if err != nil {
		return nil, err
	}
	return &PostCommentResponse{FeedID: feedID, Success: true}, nil
}

func (f *fakeWrites) ReplyCommentToFeed(_ context.Context, feedID, xsecToken, commentID, userID, content string) (*ReplyCommentResponse, error) {
	err := f.record(writeCall{Op: "reply_comment_in_feed", FeedID: feedID, XsecToken: xsecToken, CommentID: commentID, UserID: userID, Content: content}, nil)
	if err != nil {
		return nil, err
	}
	return &ReplyCommentResponse{FeedID: feedID, Success: true}, nil
}

func (f *fakeWrites) action(op, feedID, xsecToken string) (*ActionResult, error) {
	if err := f.record(writeCall{Op: op, FeedID: feedID, XsecToken: xsecToken}, nil); err != nil {
		return nil, err
	}
	return &ActionResult{FeedID: feedID, Success: true}, nil
}

func (f *fakeWrites) LikeFeed(_ context.Context, feedID, token string) (*ActionResult, error) {
	return f.action("like", feedID, token)
}

func (f *fakeWrites) UnlikeFeed(_ context.Context, feedID, token string) (*ActionResult, error) {
	return f.action("unlike", feedID, token)
}

func (f *fakeWrites) FavoriteFeed(_ context.Context, feedID, token string) (*ActionResult, error) {
	return f.action("favorite", feedID, token)
}

func (f *fakeWrites) UnfavoriteFeed(_ context.Context, feedID, token string) (*ActionResult, error) {
	return f.action("unfavorite", feedID, token)
}

func (f *fakeWrites) DeleteCookies(_ context.Context) error {
	return f.record(writeCall{Op: "delete_cookies"}, nil)
}

// ---- 整套装配 ----

type rigOptions struct {
	perAction     bool
	noDuo         bool
	noRecords     bool
	recordTimeout time.Duration
	duoTransport  http.RoundTripper
	wrapMedia     func(mediaStager) mediaStager
	noInbox       bool
}

type rig struct {
	t         *testing.T
	home      string
	inbox     string
	statePath string
	clock     *fakeClock
	duo       *fakeDuo
	bridge    *fakeBridge
	writes    *fakeWrites
	app       *AppServer
	gate      *writeGate
	base      string
	options   rigOptions
}

// isolateEnv 让任何路径都落在临时目录里：不碰真实 HOME、cookie、状态文件。
func isolateEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", home)
	t.Setenv("COOKIES_PATH", filepath.Join(home, "cookies.json"))
	t.Setenv("XHS_BASE_URL", "")
	return home
}

func newRig(t *testing.T, options rigOptions) *rig {
	t.Helper()
	home := isolateEnv(t)
	r := &rig{
		t:         t,
		home:      home,
		statePath: filepath.Join(home, "gate-state.json"),
		clock:     newFakeClock(),
		duo:       newFakeDuo(t),
		bridge:    newFakeBridge(t),
		writes:    &fakeWrites{},
		options:   options,
	}
	if !options.noInbox {
		r.inbox = filepath.Join(t.TempDir(), "inbox")
		if err := os.Mkdir(r.inbox, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r.gate = r.newGate()
	r.app = NewAppServer(NewXiaohongshuService())
	r.app.writes = r.writes
	r.app.gate = r.gate
	server := httptest.NewServer(setupRoutes(r.app))
	t.Cleanup(server.Close)
	// 清理按后进先出：先断开假 Duo 的长轮询，等着批准的工具调用才能结束。
	t.Cleanup(r.duo.server.CloseClientConnections)
	r.base = server.URL
	return r
}

// newGate 也用来模拟“服务重启”：同一状态文件，新进程。
func (r *rig) newGate() *writeGate {
	var duo duoClient
	if !r.options.noDuo {
		duo = r.duo.client(r.options.duoTransport)
	}
	var records *recordClient
	if !r.options.noRecords {
		records = r.bridge.client(r.options.recordTimeout)
	}
	var media mediaStager = newMediaStore(r.inbox, filepath.Join(r.home, "media"))
	if r.options.wrapMedia != nil {
		media = r.options.wrapMedia(media)
	}
	return newWriteGate(gateConfig{
		PerAction:      r.options.perAction,
		DefaultMinutes: 60,
		Duo:            duo,
		Records:        records,
		Media:          media,
		StatePath:      r.statePath,
		Clock:          r.clock,
	})
}

func (r *rig) restart() {
	fresh := r.newGate()
	r.gate = fresh
	r.app.gate = fresh
}

type windowReply struct {
	Status        int
	State         string  `json:"state"`
	ExpiresAt     *string `json:"expiresAt"`
	Minutes       *int    `json:"minutes"`
	Initiator     *string `json:"initiator"`
	PendingID     *string `json:"pendingId"`
	Cancelled     bool    `json:"cancelled"`
	CooldownUntil *string `json:"cooldownUntil"`
	Error         string  `json:"error"`
}

func (r *rig) window(method, path, body string) windowReply {
	r.t.Helper()
	resp := send(r.t, method, r.base+path, body, nil)
	var reply windowReply
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		r.t.Fatalf("%s %s: decode: %v", method, path, err)
	}
	reply.Status = resp.StatusCode
	return reply
}

func (r *rig) status() windowReply { return r.window(http.MethodGet, "/write-window", "") }

func (r *rig) openRequest(body string) windowReply {
	if body == "" {
		body = "{}"
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(body), &fields) == nil && fields != nil && fields["issue"] == nil {
		fields["issue"] = json.RawMessage(`"` + testIssue + `"`)
		data, _ := json.Marshal(fields)
		body = string(data)
	}
	return r.window(http.MethodPost, "/write-window/open", body)
}

func (r *rig) closeRequest(body string) windowReply {
	return r.window(http.MethodPost, "/write-window/close", body)
}

func (r *rig) waitState(state string) windowReply {
	r.t.Helper()
	var last windowReply
	eventually(r.t, "window state "+state, func() bool {
		last = r.status()
		return last.State == state
	})
	return last
}

// waitIdle 等待批名额放开。
func (r *rig) waitIdle() {
	r.t.Helper()
	eventually(r.t, "slot released", func() bool { return r.status().PendingID == nil })
}

// openWindow 走完整流程：开窗请求 → 推送 → 批准。
func (r *rig) openWindow(body string) fakePush {
	r.t.Helper()
	opened := func() int {
		return strings.Count(strings.Join(r.bridge.messages(), "\n"), " 已打开 ")
	}
	before := opened()
	if reply := r.openRequest(body); reply.Status != http.StatusAccepted {
		r.t.Fatalf("open: status = %d (%s)", reply.Status, reply.Error)
	}
	push := r.duo.waitPush()
	r.duo.approve()
	r.waitState("open")
	r.waitIdle()
	if !r.options.noRecords {
		// 开窗记录在放行之后发；等它到了，后面按顺序看记录才稳定。
		eventually(r.t, "opened record", func() bool { return opened() > before })
	}
	return push
}

func (r *rig) client(ctx context.Context) *mcp.ClientSession {
	r.t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "fly6437", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: r.base + "/write/mcp"}, nil)
	if err != nil {
		r.t.Fatalf("connect /write/mcp: %v", err)
	}
	r.t.Cleanup(func() { _ = session.Close() })
	return session
}

type toolReply struct {
	Text    string
	IsError bool
}

func toolText(result *mcp.CallToolResult) toolReply {
	texts := []string{}
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			texts = append(texts, text.Text)
		}
	}
	return toolReply{Text: strings.Join(texts, "\n"), IsError: result.IsError}
}

func (r *rig) call(session *mcp.ClientSession, name string, args map[string]any) toolReply {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if slices.Contains(writeTools, name) && args["issue"] == nil {
		args = maps.Clone(args)
		if args == nil {
			args = make(map[string]any)
		}
		args["issue"] = testIssue
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		r.t.Errorf("call %s: %v", name, err)
		return toolReply{Text: err.Error(), IsError: true}
	}
	return toolText(result)
}

// callAsync 用在要等手机批准的调用上。
func (r *rig) callAsync(session *mcp.ClientSession, name string, args map[string]any) <-chan toolReply {
	done := make(chan toolReply, 1)
	go func() { done <- r.call(session, name, args) }()
	return done
}

func waitReply(t *testing.T, done <-chan toolReply) toolReply {
	t.Helper()
	select {
	case reply := <-done:
		return reply
	case <-time.After(10 * time.Second):
		t.Fatal("tool call did not return")
		return toolReply{}
	}
}

// inboxFile 往交接目录放一个文件，返回路径和 SHA-256。
func (r *rig) inboxFile(name, content string) (string, string) {
	r.t.Helper()
	path := filepath.Join(r.inbox, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	return path, hex.EncodeToString(sum[:])
}

func basicDigest(t *testing.T, header string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(header, "Basic "))
	if err != nil {
		t.Fatal(err)
	}
	_, digest, _ := strings.Cut(string(raw), ":")
	return digest
}
