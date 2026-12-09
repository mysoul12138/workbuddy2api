package scheduler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

// 保活只在临期时刷新（schedule.keepalive_refresh_within_days，默认 3 天）。
//
// 目的不是省请求，而是缩小「上一代 refreshToken 已被作废、却被别的进程/客户端
// 晚一步使用」的暴露面：每次 rotation 都会让旧 RT 失效，旧 RT 一旦晚于宽限期
// 被重放，上游按复用检测撤销整条会话（2019 起 Keycloak 的默认行为，实测响应头
// `WWW-Authenticate: ... "Session has been revoked"`）。AT 实测约 60 天有效，
// 每天全刷等于把暴露面乘以 30。手动触发必须保持全刷，否则「点一下验刷新」失效。

func keepaliveTestServer(hits *int64) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/token/refresh") {
			atomic.AddInt64(hits, 1)
			w.Write([]byte(`{"code":0,"data":{"accessToken":"at2","refreshToken":"rt2","expiresIn":5184000}}`))
			return
		}
		w.Write([]byte(`{"code":0,"data":{}}`))
	}))
}

func keepaliveTestScheduler(t *testing.T, srv *httptest.Server, withinDays int, expiresIn time.Duration) (*Scheduler, *pool.Pool) {
	t.Helper()
	p := pool.New("")
	p.Add(&auth.Auth{
		UID:          "u1",
		AccessToken:  "at1",
		RefreshToken: "rt1",
		ExpiresAt:    time.Now().Add(expiresIn).Unix(),
	})
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	return New(Config{Pool: p, Upstream: up, KeepaliveRefreshWithinDays: withinDays}), p
}

func TestKeepaliveSkipsNonExpiringAccounts(t *testing.T) {
	var hits int64
	srv := keepaliveTestServer(&hits)
	defer srv.Close()

	s, _ := keepaliveTestScheduler(t, srv, 3, 40*24*time.Hour) // 还有 40 天，不该刷
	s.runKeepalive(triggerSchedule)

	if got := atomic.LoadInt64(&hits); got != 0 {
		t.Fatalf("未临期的号不该刷新，上游被打了 %d 次", got)
	}
	r := s.Ledger().Runs()["keepalive"]
	if r.Total != 0 || r.Skipped != 1 || r.Fail != 0 {
		t.Fatalf("应记 skipped=1 total=0，got %+v", r)
	}
}

func TestKeepaliveRefreshesExpiringAccount(t *testing.T) {
	var hits int64
	srv := keepaliveTestServer(&hits)
	defer srv.Close()

	s, _ := keepaliveTestScheduler(t, srv, 3, 24*time.Hour) // 还剩 1 天，临期
	s.runKeepalive(triggerSchedule)

	if got := atomic.LoadInt64(&hits); got != 1 {
		t.Fatalf("临期号应刷新 1 次，got %d", got)
	}
	r := s.Ledger().Runs()["keepalive"]
	if r.Total != 1 || r.OK != 1 {
		t.Fatalf("应记 total=1 ok=1，got %+v", r)
	}
}

func TestKeepaliveManualAlwaysRefreshes(t *testing.T) {
	var hits int64
	srv := keepaliveTestServer(&hits)
	defer srv.Close()

	s, _ := keepaliveTestScheduler(t, srv, 3, 40*24*time.Hour)
	s.RunKeepaliveNow() // 手动：不管临不临期都刷，保持「点一下验刷新」

	if got := atomic.LoadInt64(&hits); got != 1 {
		t.Fatalf("手动触发应刷新 1 次，got %d", got)
	}
}

func TestKeepaliveZeroWindowKeepsLegacyBehavior(t *testing.T) {
	var hits int64
	srv := keepaliveTestServer(&hits)
	defer srv.Close()

	s, _ := keepaliveTestScheduler(t, srv, 0, 40*24*time.Hour) // 0 = 每天全刷（旧行为）
	s.runKeepalive(triggerSchedule)

	if got := atomic.LoadInt64(&hits); got != 1 {
		t.Fatalf("配置 0 时应退回每天全刷，got %d", got)
	}
}
