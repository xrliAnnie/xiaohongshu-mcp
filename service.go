package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/sirupsen/logrus"
	"github.com/xpzouying/xiaohongshu-mcp/browser"
	"github.com/xpzouying/xiaohongshu-mcp/configs"
	"github.com/xpzouying/xiaohongshu-mcp/cookies"
	"github.com/xpzouying/xiaohongshu-mcp/pkg/downloader"
	"github.com/xpzouying/xiaohongshu-mcp/pkg/xhsutil"
	"github.com/xpzouying/xiaohongshu-mcp/xiaohongshu"
)

// XiaohongshuService 小红书业务服务
type XiaohongshuService struct {
	openLogin func(ctx context.Context) (loginSession, error)
}

const (
	shortBrowserOperationTimeout = 90 * time.Second
	loginOperationTimeout        = 60 * time.Second
	savedContentTimeout          = 5 * time.Minute
	publishContentTimeout        = 8 * time.Minute
	publishVideoTimeout          = 15 * time.Minute
	feedDetailTimeout            = 12 * time.Minute
	loginScanTimeout             = 4 * time.Minute
)

// NewXiaohongshuService 创建小红书服务实例
func NewXiaohongshuService() *XiaohongshuService {
	return &XiaohongshuService{openLogin: openBrowserLogin}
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
	Title           string `json:"title"`
	Content         string `json:"content"`
	Images          int    `json:"images"`
	Status          string `json:"status"`
	PostID          string `json:"post_id,omitempty"`
	LinkUnavailable string `json:"link_unavailable,omitempty"`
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
	Title           string `json:"title"`
	Content         string `json:"content"`
	Video           string `json:"video"`
	Status          string `json:"status"`
	PostID          string `json:"post_id,omitempty"`
	LinkUnavailable string `json:"link_unavailable,omitempty"`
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

	b, err := newBrowser(ctx)
	if err != nil {
		return nil, err
	}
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

// loginSession 是扫码登录用的浏览器会话。
type loginSession interface {
	fetchQrcode(ctx context.Context) (string, bool, error)
	waitForLogin(ctx context.Context) bool
	save() error
	close()
}

type browserLogin struct {
	browser *browser.Browser
	page    *rod.Page
	action  *xiaohongshu.LoginAction
	once    sync.Once
}

// openBrowserLogin 的浏览器寿命跟着 ctx。
func openBrowserLogin(ctx context.Context) (loginSession, error) {
	b, err := newBrowser(ctx)
	if err != nil {
		return nil, err
	}
	session := &browserLogin{browser: b}
	opened := false
	defer func() {
		if !opened { // NewPage 可能 panic
			session.close()
		}
	}()
	session.page = b.NewPage()
	session.action = xiaohongshu.NewLogin(session.page)
	opened = true
	return session, nil
}

func (l *browserLogin) fetchQrcode(ctx context.Context) (string, bool, error) {
	return l.action.FetchQrcodeImage(ctx)
}

func (l *browserLogin) waitForLogin(ctx context.Context) bool { return l.action.WaitForLogin(ctx) }

func (l *browserLogin) save() error { return saveCookies(l.page) }

func (l *browserLogin) close() {
	l.once.Do(func() {
		if l.page != nil {
			_ = l.page.Close()
		}
		l.browser.Close()
	})
}

// GetLoginQrcode 获取登录的扫码二维码。
// 取到二维码就返回，同一个浏览器交给后台等扫码，所以浏览器挂在后台的 4 分钟 context 上；
// 取码只用从它派生的短 context，调用方取消时一起停。
func (s *XiaohongshuService) GetLoginQrcode(ctx context.Context) (*LoginQrcodeResponse, error) {
	sessionCtx, cancelSession := context.WithTimeout(context.Background(), loginScanTimeout)
	handedOff := false
	defer func() {
		if !handedOff {
			cancelSession()
		}
	}()
	fetchCtx, cancelFetch := context.WithTimeout(sessionCtx, loginOperationTimeout)
	defer cancelFetch()
	stopFollowing := context.AfterFunc(ctx, cancelFetch)
	defer stopFollowing()

	session, err := s.openLogin(sessionCtx)
	if err != nil {
		return nil, err
	}
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			session.close()
			cancelSession()
		})
	}
	defer func() {
		if !handedOff {
			cleanup()
		}
	}()

	img, loggedIn, err := session.fetchQrcode(fetchCtx)
	if err != nil {
		return nil, err
	}

	remaining := "0s"
	if !loggedIn {
		if deadline, ok := sessionCtx.Deadline(); ok {
			remaining = time.Until(deadline).Round(time.Second).String()
		}
		handedOff = true
		go func() {
			runWithPanicSafeCleanup(cleanup, func() {
				if session.waitForLogin(sessionCtx) {
					if er := session.save(); er != nil {
						logrus.Errorf("failed to save cookies: %v", er)
					}
				}
			})
		}()
	}

	return &LoginQrcodeResponse{
		Timeout:    remaining,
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
	receipt, err := s.publishContent(ctx, content)
	if err != nil {
		logrus.Errorf("发布内容失败: title=%s %v", content.Title, err)
		return nil, err
	}

	response := &PublishResponse{
		Title:           req.Title,
		Content:         req.Content,
		Images:          len(imagePaths),
		Status:          "发布完成",
		PostID:          receipt.PostID,
		LinkUnavailable: receipt.LinkUnavailable,
	}

	return response, nil
}

// processImages 处理图片列表，支持URL下载和本地路径
func (s *XiaohongshuService) processImages(images []string) ([]string, error) {
	processor := downloader.NewImageProcessor()
	return processor.ProcessImages(images)
}

// publishContent 执行内容发布
func (s *XiaohongshuService) publishContent(ctx context.Context, content xiaohongshu.PublishImageContent) (xiaohongshu.PublishReceipt, error) {
	b, err := newBrowser(ctx)
	if err != nil {
		return xiaohongshu.PublishReceipt{}, err
	}
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	action, err := xiaohongshu.NewPublishImageAction(page)
	if err != nil {
		return xiaohongshu.PublishReceipt{}, err
	}

	// 执行发布
	return action.PublishWithReceipt(ctx, content)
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
	receipt, err := s.publishVideo(ctx, content)
	if err != nil {
		return nil, err
	}

	resp := &PublishVideoResponse{
		Title:           req.Title,
		Content:         req.Content,
		Video:           req.Video,
		Status:          "发布完成",
		PostID:          receipt.PostID,
		LinkUnavailable: receipt.LinkUnavailable,
	}
	return resp, nil
}

// publishVideo 执行视频发布
func (s *XiaohongshuService) publishVideo(ctx context.Context, content xiaohongshu.PublishVideoContent) (xiaohongshu.PublishReceipt, error) {
	b, err := newBrowser(ctx)
	if err != nil {
		return xiaohongshu.PublishReceipt{}, err
	}
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	action, err := xiaohongshu.NewPublishVideoAction(page)
	if err != nil {
		return xiaohongshu.PublishReceipt{}, err
	}

	return action.PublishVideoWithReceipt(ctx, content)
}

// ListFeeds 获取Feeds列表
func (s *XiaohongshuService) ListFeeds(ctx context.Context) (*FeedsListResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, shortBrowserOperationTimeout)
	defer cancel()

	b, err := newBrowser(ctx)
	if err != nil {
		return nil, err
	}
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	// 创建 Feeds 列表 action
	action := xiaohongshu.NewFeedsListAction(page)

	// 获取 Feeds 列表
	feeds, err := action.GetFeedsList(ctx)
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
	ctx, cancel := context.WithTimeout(ctx, shortBrowserOperationTimeout)
	defer cancel()

	b, err := newBrowser(ctx)
	if err != nil {
		return nil, err
	}
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	action := xiaohongshu.NewSearchAction(page)

	feeds, err := action.Search(ctx, keyword, limit, filters...)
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
	ctx, cancel := context.WithTimeout(ctx, feedDetailTimeout)
	defer cancel()

	b, err := newBrowser(ctx)
	if err != nil {
		return nil, err
	}
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	// 创建 Feed 详情 action
	action := xiaohongshu.NewFeedDetailAction(page)

	// 获取 Feed 详情
	result, err := action.GetFeedDetailWithConfig(ctx, feedID, xsecToken, loadAllComments, config)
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
	ctx, cancel := context.WithTimeout(ctx, shortBrowserOperationTimeout)
	defer cancel()

	b, err := newBrowser(ctx)
	if err != nil {
		return nil, err
	}
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	action := xiaohongshu.NewUserProfileAction(page)

	result, err := action.UserProfile(ctx, userID, xsecToken)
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

	b, err := newBrowser(ctx)
	if err != nil {
		return nil, err
	}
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

	b, err := newBrowser(ctx)
	if err != nil {
		return nil, err
	}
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

	b, err := newBrowser(ctx)
	if err != nil {
		return nil, err
	}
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

	b, err := newBrowser(ctx)
	if err != nil {
		return nil, err
	}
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

	b, err := newBrowser(ctx)
	if err != nil {
		return nil, err
	}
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

	b, err := newBrowser(ctx)
	if err != nil {
		return nil, err
	}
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

// newBrowser 的浏览器寿命跟着这次操作的 context。
func newBrowser(ctx context.Context) (*browser.Browser, error) {
	return browser.NewBrowser(ctx, configs.IsHeadless(), browser.WithBinPath(configs.GetBinPath()))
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

// withBrowserPage 执行需要浏览器页面的操作的通用函数
func withBrowserPage(ctx context.Context, fn func(*rod.Page) error) error {
	b, err := newBrowser(ctx)
	if err != nil {
		return err
	}
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	return fn(page)
}

// GetMyProfile 获取当前登录用户的个人信息
func (s *XiaohongshuService) GetMyProfile(ctx context.Context) (*UserProfileResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, shortBrowserOperationTimeout)
	defer cancel()

	var result *xiaohongshu.UserProfileResponse
	var err error

	err = withBrowserPage(ctx, func(page *rod.Page) error {
		action := xiaohongshu.NewUserProfileAction(page)
		result, err = action.GetMyProfileViaSidebar(ctx)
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
	ctx, cancel := context.WithTimeout(ctx, savedContentTimeout)
	defer cancel()

	b, err := newBrowser(ctx)
	if err != nil {
		return nil, err
	}
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	action := xiaohongshu.NewSavedContentAction(page)
	return action.ListCollections(ctx, limit)
}

// GetCollectionContent 获取指定专辑的内容
func (s *XiaohongshuService) GetCollectionContent(ctx context.Context, collectionID string, limit int) (*BoardNotesResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, savedContentTimeout)
	defer cancel()

	b, err := newBrowser(ctx)
	if err != nil {
		return nil, err
	}
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	action := xiaohongshu.NewSavedContentAction(page)
	notes, total, err := action.GetCollectionContent(ctx, collectionID, limit)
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
	ctx, cancel := context.WithTimeout(ctx, savedContentTimeout)
	defer cancel()

	b, err := newBrowser(ctx)
	if err != nil {
		return nil, err
	}
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	action := xiaohongshu.NewSavedContentAction(page)
	feeds, err := action.ListSavedContent(ctx, limit)
	if err != nil {
		return nil, err
	}

	return &FeedsListResponse{
		Feeds: feeds,
		Count: len(feeds),
	}, nil
}
