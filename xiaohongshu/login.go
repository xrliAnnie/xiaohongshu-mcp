package xiaohongshu

import (
	"context"
	"time"

	"github.com/go-rod/rod"
	"github.com/pkg/errors"
	"github.com/xpzouying/xiaohongshu-mcp/configs"
)

type LoginAction struct {
	page *rod.Page
}

func NewLogin(page *rod.Page) *LoginAction {
	return &LoginAction{page: page}
}

func (a *LoginAction) CheckLoginStatus(ctx context.Context) (bool, error) {
	pp := a.page.Context(ctx).Timeout(60 * time.Second)
	pp.MustNavigate(configs.BaseURL() + "/explore").MustWaitLoad()

	time.Sleep(1 * time.Second)

	exists, _, err := pp.Has(`.main-container .user .link-wrapper .channel`)
	if err != nil {
		return false, errors.Wrap(err, "check login status failed")
	}

	if !exists {
		return false, errors.Wrap(err, "login status element not found")
	}

	return true, nil
}

func (a *LoginAction) Login(ctx context.Context) error {
	pp := a.page.Context(ctx).Timeout(60 * time.Second)

	// 导航到小红书首页，这会触发二维码弹窗
	pp.MustNavigate(configs.BaseURL() + "/explore").MustWaitLoad()

	// 等待一小段时间让页面完全加载
	time.Sleep(2 * time.Second)

	// 检查是否已经登录
	if exists, _, _ := pp.Has(".main-container .user .link-wrapper .channel"); exists {
		// 已经登录，直接返回
		return nil
	}

	// 等待扫码成功提示或者登录完成
	// 这里我们等待登录成功的元素出现，这样更简单可靠
	pp.MustElement(".main-container .user .link-wrapper .channel")

	return nil
}

func (a *LoginAction) FetchQrcodeImage(ctx context.Context) (string, bool, error) {
	pp := a.page.Context(ctx).Timeout(60 * time.Second)
	return fetchQrcodeImage(pp, configs.BaseURL()+"/explore", loginQrFlow(configs.IsRednote()))
}

// qrFlow 是从首页到登录二维码要走的步骤。
type qrFlow struct {
	clicks []qrStep
	image  string
}

type qrStep struct {
	selector string
	text     string // JS 正则；空 = 只按选择器
}

// loginQrFlow：小红书打开首页就弹出登录框；Rednote（FLY-6437）要依次点
// Log in → Use phone or QR code → QR code 标签，二维码才出来。
func loginQrFlow(rednote bool) qrFlow {
	if !rednote {
		return qrFlow{image: ".login-container .qrcode-img"}
	}
	return qrFlow{
		clicks: []qrStep{
			{selector: ".login-btn"},
			{selector: "button, [role=button], .reds-button-new", text: "/phone or QR/i"},
			{selector: "button", text: `/^\s*QR code\s*$/i`},
		},
		// 页面左下角还有一张 App 下载二维码，只认登录框里的。
		image: ".xhs-login-page .qrcode .qrcode-img",
	}
}

func fetchQrcodeImage(pp *rod.Page, url string, flow qrFlow) (string, bool, error) {
	// 导航到首页
	pp.MustNavigate(url).MustWaitLoad()

	// 等待一小段时间让页面完全加载
	time.Sleep(2 * time.Second)

	// 检查是否已经登录
	if exists, _, _ := pp.Has(".main-container .user .link-wrapper .channel"); exists {
		return "", true, nil
	}

	for _, step := range flow.clicks {
		if step.text == "" {
			pp.MustElement(step.selector).MustClick()
		} else {
			pp.MustElementR(step.selector, step.text).MustClick()
		}
	}

	// 获取二维码图片
	src, err := pp.MustElement(flow.image).Attribute("src")
	if err != nil {
		return "", false, errors.Wrap(err, "get qrcode src failed")
	}
	if src == nil || len(*src) == 0 {
		return "", false, errors.New("qrcode src is empty")
	}

	return *src, false, nil
}

func (a *LoginAction) WaitForLogin(ctx context.Context) bool {
	// 扫码轮询由调用方的 4 分钟 context 统一控制，不能在这里缩短为 60 秒。
	pp := a.page.Context(ctx)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			el, err := pp.Element(".main-container .user .link-wrapper .channel")
			if err == nil && el != nil {
				return true
			}
		}
	}
}
