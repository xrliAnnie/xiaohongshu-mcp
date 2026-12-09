package xiaohongshu

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/go-rod/rod/lib/proto"
)

const fixturePublishURL = "https://edith.xiaohongshu.com/web_api/sns/v2/note"

func TestPublishReceiptMatchesOnlyItsSubmitFLY7338(t *testing.T) {
	var image, video publishObservation
	send := func(observation *publishObservation, id, method, address string) {
		observation.request(&proto.NetworkRequestWillBeSent{
			RequestID: proto.NetworkRequestID(id),
			Request:   &proto.NetworkRequest{Method: method, URL: address},
		})
	}
	reply := func(observation *publishObservation, id, address string, status int) error {
		return observation.response(&proto.NetworkResponseReceived{
			RequestID: proto.NetworkRequestID(id),
			Response:  &proto.NetworkResponse{Status: status, URL: address},
		})
	}
	send(&image, "preflight", "OPTIONS", fixturePublishURL)
	send(&image, "similar", "POST", fixturePublishURL+"/upload")
	send(&image, "foreign", "POST", "https://other.invalid/web_api/sns/v2/note")
	send(&image, "userinfo", "POST", strings.Replace(fixturePublishURL, "https://", "https://other@", 1))
	if image.requestID != "" {
		t.Fatalf("unrelated request accepted: %s", image.requestID)
	}

	send(&image, "image", "POST", fixturePublishURL)
	send(&video, "video", "POST", fixturePublishURL)
	send(&image, "later", "POST", fixturePublishURL)
	if reply(&image, "video", fixturePublishURL, 403) != nil ||
		reply(&image, "image", "https://other.invalid/web_api/sns/v2/note", 403) != nil {
		t.Fatal("unrelated HTTP rejection changed this submission")
	}
	if image.hasReply || video.hasReply || image.matches("later") {
		t.Fatal("foreign, redirected, or later request changed this submission")
	}

	if reply(&image, "image", fixturePublishURL, 200) != nil ||
		reply(&video, "video", fixturePublishURL, 202) != nil {
		t.Fatal("2xx response was treated as a rejection")
	}
	if !image.hasReply || image.status != 200 || !image.matches("image") ||
		!video.hasReply || video.status != 202 || !video.matches("video") {
		t.Fatalf("receipts crossed: image=%+v video=%+v", image, video)
	}

	var denied publishObservation
	send(&denied, "denied", "POST", fixturePublishURL)
	if err := reply(&denied, "denied", fixturePublishURL, 403); !errors.Is(err, ErrPublishRejected) {
		t.Fatalf("HTTP rejection must be known from headers alone: %v", err)
	}
}

func TestParsePublishReceiptFLY7338(t *testing.T) {
	const id = "64f1a2b3c4d5e6f7a8b9c0d1"
	const valid = `{"success":true,"data":{"id":"` + id + `","share_link":"https://other.invalid/secret"}}`
	for _, tc := range []struct {
		name, body, reason string
		status             int
		base64, rejected   bool
	}{
		{name: "success", body: valid, status: 200},
		{name: "encoded success", body: valid, status: 200, base64: true},
		{name: "no ID", body: `{"success":true,"data":{}}`, status: 200, reason: "笔记 ID"},
		{name: "unsafe ID", body: `{"success":true,"data":{"id":"123?xsec_token=secret"}}`, status: 200, reason: "笔记 ID"},
		{name: "missing success proof", body: `{"data":{"id":"` + id + `"}}`, status: 200, reason: "格式"},
		{name: "malformed", body: "{", status: 200, reason: "格式"},
		{name: "oversized", body: strings.Repeat(" ", maxPublishReceiptBytes) + valid, status: 200, reason: "无法读取"},
		{name: "non-success HTTP", body: valid, status: 503, rejected: true},
		{name: "explicit rejection", body: `{"success":false,"msg":"secret"}`, status: 200, rejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if tc.base64 {
				body = base64.StdEncoding.EncodeToString([]byte(body))
			}
			got, err := parsePublishReceipt(tc.status, &proto.NetworkGetResponseBodyResult{Body: body, Base64Encoded: tc.base64})
			switch {
			case tc.rejected:
				if err == nil || err.Error() != "平台回包明确拒绝本次发布（以主页为准，确认没发出再重试）" || got != (PublishReceipt{}) {
					t.Fatalf("rejection: got %+v, err %v", got, err)
				}
			case tc.reason != "":
				if err != nil || got.PostID != "" || !strings.Contains(got.LinkUnavailable, tc.reason) {
					t.Fatalf("fallback: got %+v, err %v", got, err)
				}
			default:
				if err != nil || got.PostID != id || got.LinkUnavailable != "" {
					t.Fatalf("success: got %+v, err %v", got, err)
				}
			}
		})
	}
	if got, err := parsePublishReceipt(200, nil); err != nil || got.PostID != "" || got.LinkUnavailable == "" {
		t.Fatalf("missing body: got %+v, err %v", got, err)
	}
}
