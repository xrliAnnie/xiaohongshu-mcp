package xiaohongshu

// FLY-6437 范围补充：Rednote 未登录页不自动弹登录框，要点开才有二维码。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/xpzouying/xiaohongshu-mcp/browser"
)

// newTestBrowser 起一个本地用的浏览器；XHS_TEST_BROWSER_BIN 指定二进制。
func newTestBrowser(t *testing.T, headless bool) *browser.Browser {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	b, err := browser.NewBrowser(ctx, headless, browser.WithBinPath(os.Getenv("XHS_TEST_BROWSER_BIN")))
	require.NoError(t, err)
	return b
}

func TestLoginQrFlowPerSite(t *testing.T) {
	original := loginQrFlow(false)
	require.Empty(t, original.clicks, "小红书打开页面就弹出登录框")
	require.Equal(t, ".login-container .qrcode-img", original.image)

	rednote := loginQrFlow(true)
	require.Equal(t, []qrStep{
		{selector: ".login-btn"},
		{selector: "button, [role=button], .reds-button-new", text: "/phone or QR/i"},
		{selector: "button", text: `/^\s*QR code\s*$/i`},
	}, rednote.clicks)
	require.Equal(t, ".xhs-login-page .qrcode .qrcode-img", rednote.image)
}

// 两个假页面按线上结构写（2026-11-30 无头实测的 DOM）。
const (
	fakeXiaohongshuLogin = `<!doctype html><html><body>
<div class="qrcode"><img class="qrcode-img" src="data:image/png;base64,DECOY"></div>
<div class="login-container"><img class="qrcode-img" src="data:image/png;base64,XHS"></div>
</body></html>`

	fakeRednoteLogin = `<!doctype html><html><body>
<div class="xhs-download-attribution-qr-code"><img class="xhs-download-attribution-qr-image" src="data:image/png;base64,APP"></div>
<div class="side-bar-component login-btn" onclick="document.getElementById('choose').hidden=false">Log in</div>
<div id="choose" hidden>
  <button class="reds-button-new">Continue with Google</button>
  <button class="reds-button-new" onclick="document.getElementById('login').hidden=false">Use phone or QR code</button>
</div>
<div class="xhs-login-page" id="login" hidden>
  <button>Phone number</button>
  <button onclick="var i=document.querySelector('.xhs-login-page .qrcode .qrcode-img');i.src='data:image/png;base64,REDNOTE';i.hidden=false">QR code</button>
  <div class="qrcode"><img class="qrcode-img" hidden src="data:image/png;base64,HIDDEN"></div>
</div>
</body></html>`

	fakeLoggedIn = `<!doctype html><html><body><div class="main-container"><div class="user"><a class="link-wrapper"><span class="channel">Me</span></a></div></div></body></html>`
)

func TestFetchQrcodeImageFixture(t *testing.T) {
	if os.Getenv("XHS_BROWSER_TESTS") == "" {
		t.Skip("set XHS_BROWSER_TESTS=1 to run local-fixture browser tests (headless Chrome)")
	}
	t.Setenv("COOKIES_PATH", filepath.Join(t.TempDir(), "cookies.json"))
	t.Setenv("TMPDIR", t.TempDir())
	pages := map[string]string{"/xhs": fakeXiaohongshuLogin, "/rednote": fakeRednoteLogin, "/logged-in": fakeLoggedIn}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(pages[r.URL.Path]))
	}))
	t.Cleanup(server.Close)

	for _, tc := range []struct {
		name, path string
		rednote    bool
		wantImage  string
		wantLogged bool
	}{
		{"xiaohongshu popup", "/xhs", false, "data:image/png;base64,XHS", false},
		{"rednote needs three clicks", "/rednote", true, "data:image/png;base64,REDNOTE", false},
		{"already logged in on rednote", "/logged-in", true, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBrowser(t, true)
			defer b.Close()
			page := b.NewPage()
			defer page.Close()

			image, loggedIn, err := fetchQrcodeImage(page.Timeout(30*time.Second), server.URL+tc.path, loginQrFlow(tc.rednote))

			require.NoError(t, err)
			require.Equal(t, tc.wantLogged, loggedIn)
			require.Equal(t, tc.wantImage, image)
		})
	}
}
