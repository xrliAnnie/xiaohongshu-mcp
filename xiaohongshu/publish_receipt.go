package xiaohongshu

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

type PublishReceipt struct {
	PostID          string
	LinkUnavailable string
}

const maxPublishReceiptBytes = 64 * 1024

// ErrPublishRejected is safe to include in a write record.
var ErrPublishRejected = errors.New("平台回包明确拒绝本次发布（以主页为准，确认没发出再重试）")

var publishNoteID = regexp.MustCompile(`^[0-9a-f]{24}$`)

func isPublishRequest(method, address string) bool {
	if method != "POST" {
		return false
	}
	u, err := url.Parse(address)
	return err == nil && u.Scheme == "https" && u.User == nil &&
		(u.Host == "edith.xiaohongshu.com" || u.Host == "edith.rednote.com") &&
		u.EscapedPath() == "/web_api/sns/v2/note"
}

type publishObservation struct {
	requestID proto.NetworkRequestID
	hasReply  bool
	status    int
}

func (o *publishObservation) request(event *proto.NetworkRequestWillBeSent) {
	if o.requestID == "" && event.Request != nil && isPublishRequest(event.Request.Method, event.Request.URL) {
		o.requestID = event.RequestID
	}
}

func (o *publishObservation) response(event *proto.NetworkResponseReceived) error {
	if o.requestID != "" && event.RequestID == o.requestID && event.Response != nil &&
		isPublishRequest("POST", event.Response.URL) {
		o.hasReply = true
		o.status = event.Response.Status
		_, err := parsePublishReceipt(o.status, nil)
		return err
	}
	return nil
}

func (o *publishObservation) matches(id proto.NetworkRequestID) bool {
	return o.requestID != "" && o.requestID == id
}

func parsePublishReceipt(status int, reply *proto.NetworkGetResponseBodyResult) (PublishReceipt, error) {
	if status < 200 || status >= 300 {
		return PublishReceipt{}, ErrPublishRejected
	}
	if reply == nil || len(reply.Body) > maxPublishReceiptBytes {
		return PublishReceipt{LinkUnavailable: "无法读取发布回包"}, nil
	}

	body := []byte(reply.Body)
	if reply.Base64Encoded {
		var err error
		body, err = base64.StdEncoding.DecodeString(reply.Body)
		if err != nil {
			return PublishReceipt{LinkUnavailable: "发布回包格式无法识别"}, nil
		}
	}
	var result struct {
		Success *bool `json:"success"`
		Data    struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil || result.Success == nil {
		return PublishReceipt{LinkUnavailable: "发布回包格式无法识别"}, nil
	}
	if !*result.Success {
		return PublishReceipt{}, ErrPublishRejected
	}
	if !publishNoteID.MatchString(result.Data.ID) {
		return PublishReceipt{LinkUnavailable: "发布回包没有有效的笔记 ID"}, nil
	}
	return PublishReceipt{PostID: result.Data.ID}, nil
}

func submitPublishAndReadReceipt(page *rod.Page) (PublishReceipt, error) {
	button, err := waitForPublishButtonClickable(page, 15*time.Second)
	if err != nil {
		return PublishReceipt{}, err
	}

	ctx, cancel := context.WithCancel(page.GetContext())
	defer cancel()
	observedPage := page.Context(ctx)
	observation := publishObservation{}
	receipt := PublishReceipt{LinkUnavailable: "未收到本次发布的回包"}
	var receiptErr error
	wait := observedPage.EachEvent(
		observation.request,
		func(event *proto.NetworkResponseReceived) bool {
			if err := observation.response(event); err != nil {
				receipt, receiptErr = PublishReceipt{}, err
				return true
			}
			return false
		},
		func(event *proto.NetworkLoadingFinished) bool {
			if !observation.matches(event.RequestID) {
				return false
			}
			if !observation.hasReply {
				receipt.LinkUnavailable = "未捕获笔记创建回包"
				return true
			}
			var body *proto.NetworkGetResponseBodyResult
			if event.EncodedDataLength <= maxPublishReceiptBytes {
				body, _ = (proto.NetworkGetResponseBody{RequestID: event.RequestID}).Call(observedPage)
			}
			receipt, receiptErr = parsePublishReceipt(observation.status, body)
			return true
		},
		func(event *proto.NetworkLoadingFailed) bool {
			if !observation.matches(event.RequestID) {
				return false
			}
			receipt.LinkUnavailable = "发布回包未完整到达"
			return true
		},
	)
	if err := clickPublishButton(page, button); err != nil {
		cancel()
		wait()
		return PublishReceipt{}, err
	}

	// 沿用提交后原有的 3 秒预算，收到本次回包就提前结束。
	timer := time.AfterFunc(3*time.Second, cancel)
	defer timer.Stop()
	wait()
	return receipt, receiptErr
}
