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
	defer pp.CancelTimeout()
	if err := pp.Navigate(configs.BaseURL() + "/explore"); err != nil {
		return false, browserStepError(ctx, a.page, "打开首页", err)
	}

	// 和收藏夹一样先等页面稳定，但慢资源不能耗尽登录检查的时间。
	stable := pp.Timeout(2 * time.Second)
	err := stable.WaitStable(time.Second)
	stable.CancelTimeout()
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return false, browserStepError(ctx, a.page, "等待首页稳定", err)
	}

	const sidebar = ".main-container .user .link-wrapper .channel"
	err = pp.Wait(rod.Eval(`(selector) =>
		document.readyState === 'complete' || !!document.querySelector(selector)`, sidebar))
	if err != nil {
		return false, browserStepError(ctx, a.page, "等待登录状态", err)
	}
	exists, _, err := pp.Has(sidebar)
	if err != nil {
		return false, browserStepError(ctx, a.page, "读取登录状态", err)
	}
	return exists, nil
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

	// 导航到小红书首页，这会触发二维码弹窗
	pp.MustNavigate(configs.BaseURL() + "/explore").MustWaitLoad()

	// 等待一小段时间让页面完全加载
	time.Sleep(2 * time.Second)

	// 检查是否已经登录
	if exists, _, _ := pp.Has(".main-container .user .link-wrapper .channel"); exists {
		return "", true, nil
	}

	// 获取二维码图片
	src, err := pp.MustElement(".login-container .qrcode-img").Attribute("src")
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
