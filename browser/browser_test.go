//go:build !windows

package browser

// T17：启动参数、-bin 时不下载、子进程不回 CDP 时 context 到期即收场。用假子进程，不起真 Chromium。

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestBrowserCommandUsesThePipeAndNoDebugPort(t *testing.T) {
	for _, headless := range []bool{true, false} {
		cmd := buildCommand("/opt/chromium", "/tmp/profile-x", headless, "")
		args := cmd.Args[1:]
		for _, want := range []string{
			"--remote-debugging-pipe", "--user-data-dir=/tmp/profile-x", "--user-agent=" + userAgent,
			"--use-mock-keychain", "--password-store=basic", "--no-first-run", "--no-default-browser-check",
		} {
			if !slices.Contains(args, want) {
				t.Errorf("headless=%v: missing %s in %v", headless, want, args)
			}
		}
		if got := slices.Contains(args, "--headless=new"); got != headless {
			t.Errorf("headless=%v: --headless=new present = %v", headless, got)
		}
		for _, arg := range args {
			if strings.HasPrefix(arg, "--remote-debugging-port") || arg == "--no-sandbox" || strings.HasPrefix(arg, "--proxy-server") {
				t.Errorf("headless=%v: unexpected %s", headless, arg)
			}
		}
	}
	withProxy := buildCommand("/opt/chromium", "/tmp/p", true, "http://proxy.invalid:8080")
	if !slices.Contains(withProxy.Args, "--proxy-server=http://proxy.invalid:8080") {
		t.Errorf("proxy flag missing: %v", withProxy.Args)
	}
}

func isolate(t *testing.T) (out string) {
	t.Helper()
	home, tmp, out := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", tmp)
	t.Setenv("COOKIES_PATH", filepath.Join(home, "cookies.json"))
	t.Setenv("XHS_PROXY", "")
	t.Setenv("XHS_TEST_OUT", out)
	previous := downloadBrowser
	downloadBrowser = func() (string, error) {
		t.Error("downloaded a browser although -bin was given")
		return "", os.ErrNotExist
	}
	t.Cleanup(func() { downloadBrowser = previous })
	return out
}

func writeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-chromium.sh")
	script := "#!/bin/sh\nfor a in \"$@\"; do case \"$a\" in --user-data-dir=*) printf '%s' \"${a#--user-data-dir=}\" > \"$XHS_TEST_OUT/profile\";; esac; done\n" + body
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func readTrimmed(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

func assertProfileRemoved(t *testing.T, out string) {
	t.Helper()
	profile := readTrimmed(t, filepath.Join(out, "profile"))
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Errorf("profile %s left behind: %v", profile, err)
	}
}

func TestNewBrowserGivesUpWithTheCallerContext(t *testing.T) {
	out := isolate(t)
	bin := writeScript(t, "/bin/sleep 60 &\nprintf '%s %s' \"$$\" \"$!\" > \"$XHS_TEST_OUT/pids\"\nwait\n")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	b, err := NewBrowser(ctx, true, WithBinPath(bin))
	if err == nil {
		b.Close()
		t.Fatal("a silent child produced a browser")
	}
	if time.Since(started) > 15*time.Second {
		t.Fatalf("returned after %s", time.Since(started))
	}
	for _, field := range strings.Fields(readTrimmed(t, filepath.Join(out, "pids"))) {
		pid, convErr := strconv.Atoi(field)
		if convErr != nil {
			t.Fatal(convErr)
		}
		eventuallyGone(t, pid)
	}
	assertProfileRemoved(t, out)
}

// 假 Chromium：对每条 CDP 请求回空结果，记下方法名和参数。
func TestHelperFakeChromium(t *testing.T) {
	if os.Getenv("XHS_TEST_CHROMIUM") != "1" {
		return
	}
	out := os.Getenv("XHS_TEST_OUT")
	_ = os.WriteFile(filepath.Join(out, "pid"), []byte(strconv.Itoa(os.Getpid())), 0o600)
	peer := newPipeTransport(os.NewFile(3, "commands"), os.NewFile(4, "responses"))
	log, err := os.OpenFile(filepath.Join(out, "methods"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		os.Exit(2)
	}
	for {
		data, err := peer.Read()
		if err != nil {
			os.Exit(0)
		}
		var request struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(data, &request) != nil {
			os.Exit(3)
		}
		_, _ = log.WriteString(request.Method + " " + string(request.Params) + "\n")
		response, _ := json.Marshal(map[string]any{"id": request.ID, "result": map[string]any{}})
		if peer.Send(response) != nil {
			os.Exit(4)
		}
	}
}

func TestNewBrowserConnectsOverThePipeAndSetsCookies(t *testing.T) {
	out := isolate(t)
	cookie := `[{"name":"web_session","value":"fixture-session","domain":".xiaohongshu.com","path":"/","expires":4102444800}]`
	if err := os.WriteFile(os.Getenv("COOKIES_PATH"), []byte(cookie), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XHS_TEST_BIN", os.Args[0])
	bin := writeScript(t, "XHS_TEST_CHROMIUM=1 exec \"$XHS_TEST_BIN\" -test.run='^TestHelperFakeChromium$'\n")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	b, err := NewBrowser(ctx, true, WithBinPath(bin))
	if err != nil {
		t.Fatal(err)
	}
	methods := readTrimmed(t, filepath.Join(out, "methods"))
	if !strings.Contains(methods, "Storage.setCookies") || !strings.Contains(methods, `"fixture-session"`) {
		t.Errorf("methods = %s", methods)
	}
	pid, err := strconv.Atoi(readTrimmed(t, filepath.Join(out, "pid")))
	if err != nil {
		t.Fatal(err)
	}
	b.Close()
	b.Close()
	eventuallyGone(t, pid)
	assertProfileRemoved(t, out)
}
