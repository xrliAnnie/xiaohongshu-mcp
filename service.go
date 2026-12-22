package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-rod/rod"
	"github.com/sirupsen/logrus"
	"github.com/xpzouying/headless_browser"
	"github.com/xpzouying/xiaohongshu-mcp/browser"
	"github.com/xpzouying/xiaohongshu-mcp/configs"
	"github.com/xpzouying/xiaohongshu-mcp/cookies"
	"github.com/xpzouying/xiaohongshu-mcp/pkg/downloader"
	"github.com/xpzouying/xiaohongshu-mcp/pkg/xhsutil"
	"github.com/xpzouying/xiaohongshu-mcp/xiaohongshu"
)

// XiaohongshuService 小红书业务服务
type XiaohongshuService struct {
	reads                *ReadGate // 所有读取共用的限速闸门（FLY-7828）
	directSearchSequence atomic.Uint64
}

const (
	shortBrowserOperationTimeout = 90 * time.Second
	loginOperationTimeout        = 60 * time.Second
	savedContentTimeout          = 5 * time.Minute
	publishContentTimeout        = 8 * time.Minute
	publishVideoTimeout          = 15 * time.Minute
	feedDetailTimeout            = 12 * time.Minute
)

// NewXiaohongshuService 创建小红书服务实例
func NewXiaohongshuService() *XiaohongshuService {
	return &XiaohongshuService{reads: NewReadGate(DefaultReadLimits())}
}

// PublishRequest 发布请求
type PublishRequest struct {
	Title      string   `json:"title" binding:"required"`
	Content    string   `json:"content" binding:"required"`
	Images     []string `json:"images" binding:"required,min=1"`
	Tags       []string `json:"tags,omitempty"`
	ScheduleAt string   `json:"schedule_at,omitempty"` // 定时发布时间，ISO8601格式，为空则立即发布
	IsOriginal bool     `json:"is_original,omitempty"` // 是否声明原创
	Visibility string   `json:"visibility,omitempty"`  // 可见范围: "公开可见"(默认), "仅自己可见", "仅互关好友可见"
	Products   []string `json:"products,omitempty"`    // 商品关键词列表，用于绑定带货商品
}

// LoginStatusResponse 登录状态响应
type LoginStatusResponse struct {
	IsLoggedIn bool   `json:"is_logged_in"`
	Username   string `json:"username,omitempty"`
}

// LoginQrcodeResponse 登录扫码二维码
type LoginQrcodeResponse struct {
	Timeout    string `json:"timeout"`
	IsLoggedIn bool   `json:"is_logged_in"`
	Img        string `json:"img,omitempty"`
}

// PublishResponse 发布响应
type PublishResponse struct {
	Title   string `json:"title"`
	Content string `json:"content"`
	Images  int    `json:"images"`
	Status  string `json:"status"`
	PostID  string `json:"post_id,omitempty"`
}

// PublishVideoRequest 发布视频请求（仅支持本地单个视频文件）
type PublishVideoRequest struct {
	Title      string   `json:"title" binding:"required"`
	Content    string   `json:"content" binding:"required"`
	Video      string   `json:"video" binding:"required"`
	Tags       []string `json:"tags,omitempty"`
	ScheduleAt string   `json:"schedule_at,omitempty"` // 定时发布时间，ISO8601格式，为空则立即发布
	Visibility string   `json:"visibility,omitempty"`  // 可见范围: "公开可见"(默认), "仅自己可见", "仅互关好友可见"
	Products   []string `json:"products,omitempty"`    // 商品关键词列表，用于绑定带货商品
}

// PublishVideoResponse 发布视频响应
type PublishVideoResponse struct {
	Title   string `json:"title"`
	Content string `json:"content"`
	Video   string `json:"video"`
	Status  string `json:"status"`
	PostID  string `json:"post_id,omitempty"`
}

// FeedsListResponse Feeds列表响应
type FeedsListResponse struct {
	Feeds []xiaohongshu.Feed `json:"feeds"`
	Count int                `json:"count"`
}

// BoardNotesResponse 专辑笔记响应
//
// Count = 实际枚举到的可服务笔记数；Total = 收藏夹 saved 计数（含已删除/不可见，
// 来自 board.boardDetails，0 表示未读到）。Count < Total 表示有笔记已被作者删除/
// 设为私密，平台 feed 不再返回 —— 任何方式都拿不到，属正常。
type BoardNotesResponse struct {
	Notes []xiaohongshu.BoardNote `json:"notes"`
	Count int                     `json:"count"`
	Total int                     `json:"total"`
}

// UserProfileResponse 用户主页响应
type UserProfileResponse struct {
	UserBasicInfo xiaohongshu.UserBasicInfo      `json:"userBasicInfo"`
	Interactions  []xiaohongshu.UserInteractions `json:"interactions"`
	Feeds         []xiaohongshu.Feed             `json:"feeds"`
}

// DeleteCookies 删除 cookies 文件，用于登录重置
func (s *XiaohongshuService) DeleteCookies(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, loginOperationTimeout)
	defer cancel()

	if err := ctx.Err(); err != nil {
		return err
	}
	cookiePath := cookies.GetCookiesFilePath()
	cookieLoader := cookies.NewLoadCookie(cookiePath)
	return cookieLoader.DeleteCookies()
}

// CheckLoginStatus 检查登录状态
func (s *XiaohongshuService) CheckLoginStatus(ctx context.Context) (*LoginStatusResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, loginOperationTimeout)
	defer cancel()

	b := newBrowser()
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	loginAction := xiaohongshu.NewLogin(page)

	isLoggedIn, err := loginAction.CheckLoginStatus(ctx)
	if err != nil {
		return nil, err
	}

	response := &LoginStatusResponse{
		IsLoggedIn: isLoggedIn,
		Username:   configs.Username,
	}

	return response, nil
}

// GetLoginQrcode 获取登录的扫码二维码
func (s *XiaohongshuService) GetLoginQrcode(ctx context.Context) (*LoginQrcodeResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, loginOperationTimeout)
	defer cancel()

	b := newBrowser()
	var page *rod.Page
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			if page != nil {
				_ = page.Close()
			}
			b.Close()
		})
	}
	handedOff := false
	defer func() {
		if !handedOff {
			cleanup()
		}
	}()

	page = b.NewPage()

	loginAction := xiaohongshu.NewLogin(page)

	img, loggedIn, err := loginAction.FetchQrcodeImage(ctx)
	if err != nil {
		return nil, err
	}

	timeout := 4 * time.Minute

	if !loggedIn {
		go func() {
			runWithPanicSafeCleanup(cleanup, func() {
				ctxTimeout, cancel := context.WithTimeout(context.Background(), timeout)
				defer cancel()

				if loginAction.WaitForLogin(ctxTimeout) {
					if er := saveCookies(page); er != nil {
						logrus.Errorf("failed to save cookies: %v", er)
					}
				}
			})
		}()
		handedOff = true
	}

	return &LoginQrcodeResponse{
		Timeout: func() string {
			if loggedIn {
				return "0s"
			}
			return timeout.String()
		}(),
		Img:        img,
		IsLoggedIn: loggedIn,
	}, nil
}

func runWithPanicSafeCleanup(cleanup, work func()) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logrus.Errorf("login background task panicked: %v", recovered)
		}
	}()
	defer func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				logrus.Errorf("login background cleanup panicked: %v", recovered)
			}
		}()
		cleanup()
	}()
	work()
}

// PublishContent 发布内容
func (s *XiaohongshuService) PublishContent(ctx context.Context, req *PublishRequest) (*PublishResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, publishContentTimeout)
	defer cancel()

	// 验证标题长度（小红书限制：最大20个字）
	if xhsutil.CalcTitleLength(req.Title) > 20 {
		return nil, fmt.Errorf("标题长度超过限制")
	}

	// 处理图片：下载URL图片或使用本地路径
	imagePaths, err := s.processImages(req.Images)
	if err != nil {
		return nil, err
	}

	// 解析定时发布时间
	var scheduleTime *time.Time
	if req.ScheduleAt != "" {
		t, err := time.Parse(time.RFC3339, req.ScheduleAt)
		if err != nil {
			return nil, fmt.Errorf("定时发布时间格式错误，请使用 ISO8601 格式: %v", err)
		}

		// 校验定时发布时间范围：1小时至14天
		now := time.Now()
		minTime := now.Add(1 * time.Hour)
		maxTime := now.Add(14 * 24 * time.Hour)

		if t.Before(minTime) {
			return nil, fmt.Errorf("定时发布时间必须至少在1小时后，当前设置: %s，最早可选: %s",
				t.Format("2006-01-02 15:04"), minTime.Format("2006-01-02 15:04"))
		}
		if t.After(maxTime) {
			return nil, fmt.Errorf("定时发布时间不能超过14天，当前设置: %s，最晚可选: %s",
				t.Format("2006-01-02 15:04"), maxTime.Format("2006-01-02 15:04"))
		}

		scheduleTime = &t
		logrus.Infof("设置定时发布时间: %s", t.Format("2006-01-02 15:04"))
	}

	// 构建发布内容
	content := xiaohongshu.PublishImageContent{
		Title:        req.Title,
		Content:      req.Content,
		Tags:         req.Tags,
		ImagePaths:   imagePaths,
		ScheduleTime: scheduleTime,
		IsOriginal:   req.IsOriginal,
		Visibility:   req.Visibility,
		Products:     req.Products,
	}

	// 执行发布
	if err := s.publishContent(ctx, content); err != nil {
		logrus.Errorf("发布内容失败: title=%s %v", content.Title, err)
		return nil, err
	}

	response := &PublishResponse{
		Title:   req.Title,
		Content: req.Content,
		Images:  len(imagePaths),
		Status:  "发布完成",
	}

	return response, nil
}

// processImages 处理图片列表，支持URL下载和本地路径
func (s *XiaohongshuService) processImages(images []string) ([]string, error) {
	processor := downloader.NewImageProcessor()
	return processor.ProcessImages(images)
}

// publishContent 执行内容发布
func (s *XiaohongshuService) publishContent(ctx context.Context, content xiaohongshu.PublishImageContent) error {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	action, err := xiaohongshu.NewPublishImageAction(page)
	if err != nil {
		return err
	}

	// 执行发布
	return action.Publish(ctx, content)
}

// PublishVideo 发布视频（本地文件）
func (s *XiaohongshuService) PublishVideo(ctx context.Context, req *PublishVideoRequest) (*PublishVideoResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, publishVideoTimeout)
	defer cancel()

	// 标题长度校验（小红书限制：最大20个字）
	if xhsutil.CalcTitleLength(req.Title) > 20 {
		return nil, fmt.Errorf("标题长度超过限制")
	}

	// 本地视频文件校验
	if req.Video == "" {
		return nil, fmt.Errorf("必须提供本地视频文件")
	}
	if _, err := os.Stat(req.Video); err != nil {
		return nil, fmt.Errorf("视频文件不存在或不可访问: %v", err)
	}

	// 解析定时发布时间
	var scheduleTime *time.Time
	if req.ScheduleAt != "" {
		t, err := time.Parse(time.RFC3339, req.ScheduleAt)
		if err != nil {
			return nil, fmt.Errorf("定时发布时间格式错误，请使用 ISO8601 格式: %v", err)
		}

		// 校验定时发布时间范围：1小时至14天
		now := time.Now()
		minTime := now.Add(1 * time.Hour)
		maxTime := now.Add(14 * 24 * time.Hour)

		if t.Before(minTime) {
			return nil, fmt.Errorf("定时发布时间必须至少在1小时后，当前设置: %s，最早可选: %s",
				t.Format("2006-01-02 15:04"), minTime.Format("2006-01-02 15:04"))
		}
		if t.After(maxTime) {
			return nil, fmt.Errorf("定时发布时间不能超过14天，当前设置: %s，最晚可选: %s",
				t.Format("2006-01-02 15:04"), maxTime.Format("2006-01-02 15:04"))
		}

		scheduleTime = &t
		logrus.Infof("设置定时发布时间: %s", t.Format("2006-01-02 15:04"))
	}

	// 构建发布内容
	content := xiaohongshu.PublishVideoContent{
		Title:        req.Title,
		Content:      req.Content,
		Tags:         req.Tags,
		VideoPath:    req.Video,
		ScheduleTime: scheduleTime,
		Visibility:   req.Visibility,
		Products:     req.Products,
	}

	// 执行发布
	if err := s.publishVideo(ctx, content); err != nil {
		return nil, err
	}

	resp := &PublishVideoResponse{
		Title:   req.Title,
		Content: req.Content,
		Video:   req.Video,
		Status:  "发布完成",
	}
	return resp, nil
}

// publishVideo 执行视频发布
func (s *XiaohongshuService) publishVideo(ctx context.Context, content xiaohongshu.PublishVideoContent) error {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	action, err := xiaohongshu.NewPublishVideoAction(page)
	if err != nil {
		return err
	}

	return action.PublishVideo(ctx, content)
}

// ListFeeds 获取Feeds列表
func (s *XiaohongshuService) ListFeeds(ctx context.Context) (*FeedsListResponse, error) {
	var feeds []xiaohongshu.Feed
	err := s.readPage(ctx, shortBrowserOperationTimeout, func(ctx context.Context, page *rod.Page) (err error) {
		feeds, err = xiaohongshu.NewFeedsListAction(page).GetFeedsList(ctx)
		return err
	})
	if err != nil {
		logrus.Errorf("获取 Feeds 列表失败: %v", err)
		return nil, err
	}

	response := &FeedsListResponse{
		Feeds: feeds,
		Count: len(feeds),
	}

	return response, nil
}

func (s *XiaohongshuService) SearchFeeds(ctx context.Context, keyword string, limit int, filters ...xiaohongshu.FilterOption) (*FeedsListResponse, error) {
	if xiaohongshu.SearchTraceFrom(ctx) == nil {
		started := time.Now()
		trace := xiaohongshu.NewSearchTrace(0, s.directSearchSequence.Add(1), started)
		operation, cancel := context.WithDeadline(trace.Context(ctx), started.Add(searchResponseBudget))
		defer cancel()
		ctx = operation
	}
	var feeds []xiaohongshu.Feed
	err := s.readPage(ctx, shortBrowserOperationTimeout, func(ctx context.Context, page *rod.Page) (err error) {
		feeds, err = xiaohongshu.NewSearchAction(page).Search(ctx, keyword, limit, filters...)
		return err
	})
	if err != nil {
		return nil, err
	}

	response := &FeedsListResponse{
		Feeds: feeds,
		Count: len(feeds),
	}

	return response, nil
}

// GetFeedDetail 获取Feed详情
func (s *XiaohongshuService) GetFeedDetail(ctx context.Context, feedID, xsecToken string, loadAllComments bool) (*FeedDetailResponse, error) {
	return s.GetFeedDetailWithConfig(ctx, feedID, xsecToken, loadAllComments, xiaohongshu.DefaultCommentLoadConfig())
}

// GetFeedDetailWithConfig 使用配置获取Feed详情
func (s *XiaohongshuService) GetFeedDetailWithConfig(ctx context.Context, feedID, xsecToken string, loadAllComments bool, config xiaohongshu.CommentLoadConfig) (*FeedDetailResponse, error) {
	var result *xiaohongshu.FeedDetailResponse
	err := s.readPage(ctx, feedDetailTimeout, func(ctx context.Context, page *rod.Page) (err error) {
		result, err = xiaohongshu.NewFeedDetailAction(page).GetFeedDetailWithConfig(ctx, feedID, xsecToken, loadAllComments, config)
		return err
	})
	if err != nil {
		return nil, err
	}

	response := &FeedDetailResponse{
		FeedID: feedID,
		Data:   result,
	}

	return response, nil
}

// UserProfile 获取用户信息
func (s *XiaohongshuService) UserProfile(ctx context.Context, userID, xsecToken string) (*UserProfileResponse, error) {
	var result *xiaohongshu.UserProfileResponse
	err := s.readPage(ctx, shortBrowserOperationTimeout, func(ctx context.Context, page *rod.Page) (err error) {
		result, err = xiaohongshu.NewUserProfileAction(page).UserProfile(ctx, userID, xsecToken)
		return err
	})
	if err != nil {
		return nil, err
	}
	response := &UserProfileResponse{
		UserBasicInfo: result.UserBasicInfo,
		Interactions:  result.Interactions,
		Feeds:         result.Feeds,
	}

	return response, nil

}

// PostCommentToFeed 发表评论到Feed
func (s *XiaohongshuService) PostCommentToFeed(ctx context.Context, feedID, xsecToken, content string) (*PostCommentResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, feedDetailTimeout)
	defer cancel()

	b := newBrowser()
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	action := xiaohongshu.NewCommentFeedAction(page)

	if err := action.PostComment(ctx, feedID, xsecToken, content); err != nil {
		return nil, err
	}

	return &PostCommentResponse{FeedID: feedID, Success: true, Message: "评论发表成功"}, nil
}

// LikeFeed 点赞笔记
func (s *XiaohongshuService) LikeFeed(ctx context.Context, feedID, xsecToken string) (*ActionResult, error) {
	ctx, cancel := context.WithTimeout(ctx, shortBrowserOperationTimeout)
	defer cancel()

	b := newBrowser()
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	action := xiaohongshu.NewLikeAction(page)
	if err := action.Like(ctx, feedID, xsecToken); err != nil {
		return nil, err
	}
	return &ActionResult{FeedID: feedID, Success: true, Message: "点赞成功或已点赞"}, nil
}

// UnlikeFeed 取消点赞笔记
func (s *XiaohongshuService) UnlikeFeed(ctx context.Context, feedID, xsecToken string) (*ActionResult, error) {
	ctx, cancel := context.WithTimeout(ctx, shortBrowserOperationTimeout)
	defer cancel()

	b := newBrowser()
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	action := xiaohongshu.NewLikeAction(page)
	if err := action.Unlike(ctx, feedID, xsecToken); err != nil {
		return nil, err
	}
	return &ActionResult{FeedID: feedID, Success: true, Message: "取消点赞成功或未点赞"}, nil
}

// FavoriteFeed 收藏笔记
func (s *XiaohongshuService) FavoriteFeed(ctx context.Context, feedID, xsecToken string) (*ActionResult, error) {
	ctx, cancel := context.WithTimeout(ctx, shortBrowserOperationTimeout)
	defer cancel()

	b := newBrowser()
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	action := xiaohongshu.NewFavoriteAction(page)
	if err := action.Favorite(ctx, feedID, xsecToken); err != nil {
		return nil, err
	}
	return &ActionResult{FeedID: feedID, Success: true, Message: "收藏成功或已收藏"}, nil
}

// UnfavoriteFeed 取消收藏笔记
func (s *XiaohongshuService) UnfavoriteFeed(ctx context.Context, feedID, xsecToken string) (*ActionResult, error) {
	ctx, cancel := context.WithTimeout(ctx, shortBrowserOperationTimeout)
	defer cancel()

	b := newBrowser()
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	action := xiaohongshu.NewFavoriteAction(page)
	if err := action.Unfavorite(ctx, feedID, xsecToken); err != nil {
		return nil, err
	}
	return &ActionResult{FeedID: feedID, Success: true, Message: "取消收藏成功或未收藏"}, nil
}

// ReplyCommentToFeed 回复指定评论
func (s *XiaohongshuService) ReplyCommentToFeed(ctx context.Context, feedID, xsecToken, commentID, userID, content string) (*ReplyCommentResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, feedDetailTimeout)
	defer cancel()

	b := newBrowser()
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	action := xiaohongshu.NewCommentFeedAction(page)

	if err := action.ReplyToComment(ctx, feedID, xsecToken, commentID, userID, content); err != nil {
		return nil, err
	}

	return &ReplyCommentResponse{
		FeedID:          feedID,
		TargetCommentID: commentID,
		TargetUserID:    userID,
		Success:         true,
		Message:         "评论回复成功",
	}, nil
}

func newBrowser() *headless_browser.Browser {
	return browser.NewBrowser(configs.IsHeadless(), browser.WithBinPath(configs.GetBinPath()))
}

func saveCookies(page *rod.Page) error {
	cks, err := page.Browser().GetCookies()
	if err != nil {
		return err
	}

	data, err := json.Marshal(cks)
	if err != nil {
		return err
	}

	cookieLoader := cookies.NewLoadCookie(cookies.GetCookiesFilePath())
	return cookieLoader.SaveCookies(data)
}

// readPage 跑一次读取（FLY-7828）：先过限速闸门排队，拿到棒后才开浏览器；读取中站点回 461/429
// 就取消这次读取，并让闸门暂停所有读取。timeout 从拿到棒之后才开始算，排队时间不吃它。
func (s *XiaohongshuService) readPage(ctx context.Context, timeout time.Duration, fn func(ctx context.Context, page *rod.Page) error) (err error) {
	trace := xiaohongshu.SearchTraceFrom(ctx)
	finish, err := s.reads.Begin(ctx)
	if err != nil {
		return err
	}
	var searchBrowser *browser.SearchBrowser // 只有搜索有
	defer func() {
		if err != nil && searchBrowser != nil {
			trace.Diagnostic(searchBrowser.ChromiumErrors().Error())
		}
		trace.Step("交还读取名额")
		finish()
		trace.Log("release", "slot_released")
	}()

	budget, cancelBudget := context.WithTimeout(ctx, timeout)
	defer cancelBudget()
	ctx, cancel := context.WithCancelCause(budget)
	defer cancel(nil)

	var (
		once    sync.Once
		limited atomic.Pointer[ReadLimitError]
		crashed atomic.Bool
		// readFailed 只看读取本身的结果，不算之后的收尾错误。
		readFailed bool
	)
	// Flush, close the page, stop the browser, join the listener, settle the
	// result, and only then release the read slot.
	defer func() {
		recovered := recover()
		if readFailed && crashed.Load() {
			err = fmt.Errorf("页面渲染进程崩溃: %w", err)
		}
		err = settleRead(limited.Load(), recovered, err) // 限流原因仍排第一
	}()

	var watch *platformWatch
	var flushed <-chan struct{}
	defer func() {
		if watch != nil {
			trace.Step("等限流监听退出")
			watch.wait()
			if trace != nil && flushed != nil {
				<-flushed
			}
		}
	}()

	var page *rod.Page
	if trace == nil {
		b := newBrowser()
		defer b.Close()
		page = b.NewPage()
		defer page.Close()
	} else {
		trace.Step("启动浏览器")
		var b *browser.SearchBrowser
		// 搜索固定用无头，不在屏幕上开窗口；-headless 参数只管其他读取。
		b, err = browser.NewSearchBrowser(budget, true, xiaohongshu.SearchDiagnosticTimeout+fenceTimeout, browser.WithBinPath(configs.GetBinPath()))
		if err != nil {
			trace.Fail(err)
			var tail browser.ChromiumErrors
			if errors.As(err, &tail) {
				trace.Diagnostic(tail.Error())
			}
			return fmt.Errorf("启动搜索浏览器: %w", err)
		}
		searchBrowser = b
		defer func() {
			trace.Step("关闭浏览器")
			if closeErr := b.Close(budget, func() { trace.Step("等待浏览器退出") }); closeErr != nil {
				trace.Fail(closeErr)
				trace.Log("cleanup", "browser_close_error")
				if err == nil {
					err = fmt.Errorf("关闭搜索浏览器: %w", closeErr)
				}
			}
		}()
		trace.Step("创建页面")
		page, err = b.NewPage(ctx)
		if err != nil {
			trace.Fail(err)
			return fmt.Errorf("创建搜索页面: %w", err)
		}
		trace.Opened()
		defer func() {
			trace.Step("关闭页面")
			if budget.Err() != nil {
				return
			}
			if closeErr := page.Context(budget).Close(); closeErr != nil {
				trace.Fail(closeErr)
				trace.Log("cleanup", "page_close_error")
				if err == nil {
					err = fmt.Errorf("关闭搜索页面: %w", closeErr)
				}
			}
		}()
	}

	trace.Step("安装限流监听")
	var onCrash func()
	if trace != nil {
		onCrash = func() {
			crashed.Store(true)
			if run, ok := ctx.Value(searchExecutionKey{}).(*searchExecution); ok {
				run.crashed.Store(true)
			}
			trace.Log("renderer", "crashed")
			cancel(xiaohongshu.ErrRendererCrashed)
		}
	}
	watch = watchPlatformLimit(ctx, page, func(status int) {
		once.Do(func() {
			reason := s.reads.Limited(status)
			limited.Store(reason)
			if run, ok := ctx.Value(searchExecutionKey{}).(*searchExecution); ok {
				run.limited.Store(reason)
			}
			cancel(nil)
		})
	}, onCrash)
	defer func() {
		trace.Step("冲刷限流监听")
		flushed = watch.stop()
	}()
	defer func() {
		if p := recover(); p != nil {
			trace.Fail(errors.New("read panic"))
			panic(p)
		}
		readFailed = err != nil
		trace.Fail(err)
	}()

	if trace != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return fn(ctx, page)
}

// settleRead 决定一次读取最终返回什么：读到 461/429 时，不管 fn 返回的是 context canceled、
// 被打断的部分数据，还是 rod Must* 的 panic，调用方拿到的都是限流原因（数据不可信，不返回）；
// 没有限流时原样返回 fn 的错误，panic 照旧往外抛。
func settleRead(limited *ReadLimitError, recovered any, err error) error {
	if limited != nil {
		return limited
	}
	if recovered != nil {
		panic(recovered)
	}
	return err
}

// withBrowserPage 执行需要浏览器页面的操作的通用函数
func withBrowserPage(fn func(*rod.Page) error) error {
	b := newBrowser()
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	return fn(page)
}

// GetMyProfile 获取当前登录用户的个人信息
func (s *XiaohongshuService) GetMyProfile(ctx context.Context) (*UserProfileResponse, error) {
	var result *xiaohongshu.UserProfileResponse
	err := s.readPage(ctx, shortBrowserOperationTimeout, func(ctx context.Context, page *rod.Page) (err error) {
		result, err = xiaohongshu.NewUserProfileAction(page).GetMyProfileViaSidebar(ctx)
		return err
	})
	if err != nil {
		return nil, err
	}

	response := &UserProfileResponse{
		UserBasicInfo: result.UserBasicInfo,
		Interactions:  result.Interactions,
		Feeds:         result.Feeds,
	}

	return response, nil
}

// ListCollections 列出当前登录用户的收藏夹
func (s *XiaohongshuService) ListCollections(ctx context.Context, limit int) ([]xiaohongshu.Collection, error) {
	var collections []xiaohongshu.Collection
	err := s.readPage(ctx, savedContentTimeout, func(ctx context.Context, page *rod.Page) (err error) {
		collections, err = xiaohongshu.NewSavedContentAction(page).ListCollections(ctx, limit)
		return err
	})
	return collections, err
}

// GetCollectionContent 获取指定专辑的内容
func (s *XiaohongshuService) GetCollectionContent(ctx context.Context, collectionID string, limit int) (*BoardNotesResponse, error) {
	var (
		notes []xiaohongshu.BoardNote
		total int
	)
	err := s.readPage(ctx, savedContentTimeout, func(ctx context.Context, page *rod.Page) (err error) {
		notes, total, err = xiaohongshu.NewSavedContentAction(page).GetCollectionContent(ctx, collectionID, limit)
		return err
	})
	if err != nil {
		return nil, err
	}

	return &BoardNotesResponse{
		Notes: notes,
		Count: len(notes),
		Total: total,
	}, nil
}

// ListSavedContent 获取全部收藏内容
func (s *XiaohongshuService) ListSavedContent(ctx context.Context, limit int) (*FeedsListResponse, error) {
	var feeds []xiaohongshu.Feed
	err := s.readPage(ctx, savedContentTimeout, func(ctx context.Context, page *rod.Page) (err error) {
		feeds, err = xiaohongshu.NewSavedContentAction(page).ListSavedContent(ctx, limit)
		return err
	})
	if err != nil {
		return nil, err
	}

	return &FeedsListResponse{
		Feeds: feeds,
		Count: len(feeds),
	}, nil
}
