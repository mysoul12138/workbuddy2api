// risk_hold_test.go 11140 命中后的「风控连坐暂停」端到端验收：
// 命中一次就停手（不再换号继续打同一设备），并把池子置入暂停。

package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/upstream"
)

// body11140Real 上游 11140 原始 body 形状（账号级风控限制）。
const body11140Real = `{"code":11140,"msg":"request illegal","requestId":"1a2b3c4d","displayMsg":{"en":"The account has been restricted due to unusual activity","zh":"账号存在异常行为，已被限制使用"}}`

const bodySimpleChat = `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`

func TestChat11140TriggersRiskHoldAndStopsRotating(t *testing.T) {
	resetModelsCache()
	defer resetModelsCache()
	seedModelsCache([]upstream.ModelInfo{{ID: "deepseek-v4.1-flash"}})

	chatCalls := 0
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			// 只统计 chat 请求：同一个 fake transport 也会接到目录探测之类的请求。
			// 只统计 chat 请求：同一个 fake transport 也会接到目录探测之类的请求。
			if strings.Contains(r.URL.Path, "/v2/chat/completions") {
				chatCalls++
			}
			return &http.Response{
				StatusCode: 403,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body11140Real)),
			}, nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
	p := testPoolWith(
		&auth.Auth{UID: "a1", AccessToken: "at1", ExpiresAt: 9999999999},
		&auth.Auth{UID: "a2", AccessToken: "at2", ExpiresAt: 9999999999},
	)
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 3, RiskHold: 30 * time.Minute})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(bodySimpleChat)))

	// 核心断言：chat 只打了一次。旧行为会禁用该号后换下一个号继续打（连坐放大）。
	if chatCalls != 1 {
		t.Fatalf("chat 上游被打了 %d 次，want 1（11140 后必须停手）", chatCalls)
	}

	until, reason := p.RiskHold()
	if until.IsZero() {
		t.Fatal("11140 命中后池子未进入风控连坐暂停")
	}
	if reason == "" {
		t.Error("暂停原因为空，运维无法从 /status 看出为什么停")
	}
	if len(p.AvailableUIDs()) != 0 {
		t.Error("暂停期间仍有可派发账号")
	}

	// 上游错误原文仍要透传给客户端（排查需要看到 11140 原文）。
	var e hintEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("resp not json: %v body=%s", err, rec.Body)
	}
	if !strings.Contains(e.Error.Message, "request illegal") {
		t.Errorf("error.message=%q，want 含上游 11140 原文", e.Error.Message)
	}
}
