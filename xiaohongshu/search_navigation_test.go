package xiaohongshu

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/stretchr/testify/require"
	"github.com/xpzouying/xiaohongshu-mcp/browser"
	"github.com/xpzouying/xiaohongshu-mcp/configs"
)

func navigationFixturePage(t *testing.T, handler http.HandlerFunc) *rod.Page {
	t.Helper()
	if os.Getenv("XHS_BROWSER_TESTS") == "" {
		t.Skip("set XHS_BROWSER_TESTS=1 to run local browser fixtures")
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	t.Cleanup(configs.InitBaseURL)
	t.Setenv("XHS_BASE_URL", srv.URL)
	t.Setenv("XHS_PROXY", "")
	t.Setenv("COOKIES_PATH", filepath.Join(t.TempDir(), "cookies.json"))
	configs.InitBaseURL()

	b := browser.NewBrowser(true, browser.WithBinPath(isolatedFixtureChrome(t)))
	t.Cleanup(b.Close)
	page := b.NewPage()
	t.Cleanup(func() { _ = page.Close() })
	return page
}

func TestSearchReadsCurrentNotesBeforeWindowLoad(t *testing.T) {
	page := navigationFixturePage(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow-image" {
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, `<!doctype html><script>
window.__INITIAL_STATE__ = {search: {feeds: {value: []}, state: {value: 'loading'}}};
document.addEventListener('DOMContentLoaded', () => {
  window.__INITIAL_STATE__.search.feeds.value = [{id: 'fixture-note', modelType: 'note'}];
  window.__INITIAL_STATE__.search.state.value = 'success';
});
</script><img src="/slow-image">`)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	var feeds []Feed
	var err error
	require.NoError(t, rod.Try(func() {
		feeds, err = NewSearchAction(page).Search(ctx, "fixture", 1)
	}))
	require.NoError(t, err)
	require.Len(t, feeds, 1)
	require.Equal(t, "fixture-note", feeds[0].ID)
	require.Equal(t, "interactive", page.MustEval(`() => document.readyState`).String())
}

func TestSearchTimeoutClassifiesRedirectWithoutSecrets(t *testing.T) {
	page := navigationFixturePage(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/search_result" {
			http.Redirect(w, r, "/website-login/error?token=fixture-redaction-marker", http.StatusFound)
			return
		}
		fmt.Fprint(w, `<!doctype html><div class="login-container">fixture-page-body</div>`)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var err error
	require.NoError(t, rod.Try(func() {
		_, err = NewSearchAction(page).Search(ctx, "fixture-private-keyword", 1)
	}))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	for _, field := range []string{"final_url=127.0.0.1/website-login/error", "page_type=error", "ready_state=complete", "initial_state=false", "search_dom=false"} {
		require.ErrorContains(t, err, field)
	}
	for _, private := range []string{"fixture-redaction-marker", "fixture-page-body", "fixture-private-keyword", "?token="} {
		require.NotContains(t, err.Error(), private)
	}
}

func TestSearchDiagnosticAfterRequestDeadline(t *testing.T) {
	page := navigationFixturePage(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `<!doctype html><div class="login-container">private-probe-body</div>`)
	})
	page.MustNavigate(configs.BaseURL() + "/login?token=private-probe-token").MustWaitLoad()
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	require.ErrorIs(t, expired.Err(), context.DeadlineExceeded)

	boundPage := page.Context(expired)
	err := browserStepError(boundPage, "fixture probe", expired.Err())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "page_probe=ok")
	require.ErrorContains(t, err, "final_url=127.0.0.1/login")
	require.ErrorContains(t, err, "page_type=login")
	require.NotContains(t, err.Error(), "private-probe")

	require.NoError(t, page.Close())
	err = browserStepError(boundPage, "fixture probe", expired.Err())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Regexp(t, `page_probe=(browser_error|context_unavailable)\b`, err.Error())
	require.ErrorContains(t, err, "final_url=unknown")
	require.NotContains(t, err.Error(), "private-probe")
}

func isolatedFixtureChrome(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("XHS_TEST_BROWSER_BIN")
	if bin == "" {
		bin = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	}
	_, err := os.Stat(bin)
	require.NoError(t, err)
	wrapper := filepath.Join(t.TempDir(), "chrome")
	quoted := "'" + strings.ReplaceAll(bin, "'", `'\''`) + "'"
	require.NoError(t, os.WriteFile(wrapper, []byte("#!/bin/sh\nexec "+quoted+" --use-mock-keychain --password-store=basic \"$@\"\n"), 0700))
	return wrapper
}

func TestSearchTraceRecordsCurrentKeywordStage(t *testing.T) {
	page := navigationFixturePage(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `<!doctype html><div id="app">private-fixture-payload</div>`)
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	trace := NewSearchTrace(1, 2, time.Now())
	_, err := NewSearchAction(page).Search(trace.Context(ctx), "private-fixture-keyword", 12)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Contains(t, trace.Description(), "等待当前搜索结果")
	require.NotContains(t, trace.Description(), "private-fixture")
}
