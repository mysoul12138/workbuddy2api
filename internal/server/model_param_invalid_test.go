package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"workbuddy2api/internal/auth"
)

// 11133（ErrModelParamInvalid）请求级失败策略（issue #39）：
//   - 首次命中仍换号——实测存在「首个账号 11133、换号后同 body 200」的案例；
//   - 连续两个账号命中即判 body 决定性拒绝 → 400 model_param_invalid + 上游原文；
//   - 单账号池不会无限重试，同样回 400（不是 503 no_healthy_account）。
const mpBody = `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`

func TestModelParamInvalidStopsAfterTwoAccounts(t *testing.T) {
	resetModelsCache()
	defer resetModelsCache()
	calls := 0
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		calls++
		return 400, body11133Real, false
	})
	h := NewHandler(Config{Pool: testPoolWith(
		&auth.Auth{UID: "a1", AccessToken: "at1", ExpiresAt: 9999999999},
		&auth.Auth{UID: "a2", AccessToken: "at2", ExpiresAt: 9999999999},
		&auth.Auth{UID: "a3", AccessToken: "at3", ExpiresAt: 9999999999},
	), Upstream: up})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(mpBody)))

	if rec.Code != 400 {
		t.Fatalf("status=%d want 400 (bad body must not be reported as pool failure)", rec.Code)
	}
	var e hintEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("resp not json: %v body=%s", err, rec.Body)
	}
	if e.Error.Code != "model_param_invalid" {
		t.Errorf("code=%q want model_param_invalid", e.Error.Code)
	}
	if e.Error.Message != body11133Real {
		t.Errorf("message must be verbatim upstream body")
	}
	if calls != 2 {
		t.Errorf("upstream calls=%d want 2 (first account rotates, second proves determinism)", calls)
	}
}

// 换号能救的真实场景：第一个账号 11133、第二个 200 → 请求成功，不能被 fail-fast 打死。
func TestModelParamInvalidRotationCanStillSucceed(t *testing.T) {
	resetModelsCache()
	defer resetModelsCache()
	calls := 0
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		calls++
		if calls == 1 {
			return 400, body11133Real, false
		}
		return 200, sseOK, true
	})
	h := NewHandler(Config{Pool: testPoolWith(
		&auth.Auth{UID: "a1", AccessToken: "at1", ExpiresAt: 9999999999},
		&auth.Auth{UID: "a2", AccessToken: "at2", ExpiresAt: 9999999999},
	), Upstream: up})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(mpBody)))

	if rec.Code != 200 {
		t.Fatalf("status=%d want 200（首个账号 11133 后换号成功）", rec.Code)
	}
	if calls != 2 {
		t.Errorf("upstream calls=%d want 2", calls)
	}
}

// 单账号池：一次 11133 后没有号可换，末端必须是 400（不是 503 no_healthy_account）。
func TestModelParamInvalidSingleAccountReports400(t *testing.T) {
	resetModelsCache()
	defer resetModelsCache()
	calls := 0
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		calls++
		return 400, body11133Real, false
	})
	h := NewHandler(Config{Pool: testPoolWith(
		&auth.Auth{UID: "a1", AccessToken: "at1", ExpiresAt: 9999999999},
	), Upstream: up})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(mpBody)))

	if rec.Code != 400 {
		t.Fatalf("status=%d want 400", rec.Code)
	}
	if calls != 1 {
		t.Errorf("upstream calls=%d want 1", calls)
	}
	var e hintEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("resp not json: %v", err)
	}
	if e.Error.Code != "model_param_invalid" {
		t.Errorf("code=%q want model_param_invalid", e.Error.Code)
	}
}
