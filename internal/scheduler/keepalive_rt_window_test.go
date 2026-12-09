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

// 保活判据必须看**两个**寿命：AT（expiresIn，CN 实测 28 天）和 RT
// （refreshExpiresIn，CN 实测 30 天）。只盯 AT 会把 RT 放到只剩个位数天——
// 网关停摆几天后 RT 先过期，就只能重新扫码登录，比掉号更难收拾。
// 这里锁住「哪个先到都算临期」：

func rtTestServer(hits *int64) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/token/refresh") {
			atomic.AddInt64(hits, 1)
			// 带 refreshExpiresIn：验证客户端会把它写进 auth.RefreshExpiresAt
			w.Write([]byte(`{"code":0,"data":{"accessToken":"at2","refreshToken":"rt2","expiresIn":2419200,"refreshExpiresIn":2592000}}`))
			return
		}
		w.Write([]byte(`{"code":0,"data":{}}`))
	}))
}

func rtTestScheduler(t *testing.T, srv *httptest.Server, withinDays int, atIn, rtIn time.Duration) (*Scheduler, *auth.Auth) {
	t.Helper()
	p := pool.New("")
	a := &auth.Auth{
		UID:          "u1",
		AccessToken:  "at1",
		RefreshToken: "rt1",
		ExpiresAt:    time.Now().Add(atIn).Unix(),
	}
	if rtIn != 0 {
		a.RefreshExpiresAt = time.Now().Add(rtIn).Unix()
	}
	p.Add(a)
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	return New(Config{Pool: p, Upstream: up, KeepaliveRefreshWithinDays: withinDays}), a
}

func TestKeepaliveRefreshesWhenRefreshTokenExpiring(t *testing.T) {
	var hits int64
	srv := rtTestServer(&hits)
	defer srv.Close()

	// AT 还有 40 天（不临期），但 RT 只剩 2 天 → 必须刷，否则 RT 会先死。
	s, _ := rtTestScheduler(t, srv, 3, 40*24*time.Hour, 2*24*time.Hour)
	s.runKeepalive(triggerSchedule)

	if got := atomic.LoadInt64(&hits); got != 1 {
		t.Fatalf("RT 临期必须刷新，上游被打了 %d 次（期望 1）", got)
	}
	r := s.Ledger().Runs()["keepalive"]
	if r.Total != 1 || r.Skipped != 0 {
		t.Fatalf("台账 total=%d skipped=%d 期望 1/0", r.Total, r.Skipped)
	}
}

func TestKeepaliveSkipsWhenBothTokensComfortable(t *testing.T) {
	var hits int64
	srv := rtTestServer(&hits)
	defer srv.Close()

	s, _ := rtTestScheduler(t, srv, 3, 40*24*time.Hour, 20*24*time.Hour)
	s.runKeepalive(triggerSchedule)

	if got := atomic.LoadInt64(&hits); got != 0 {
		t.Fatalf("AT/RT 都充裕时不该刷新，上游被打了 %d 次", got)
	}
	if r := s.Ledger().Runs()["keepalive"]; r.Skipped != 1 {
		t.Fatalf("应记 skipped=1，实得 %d", r.Skipped)
	}
}

func TestKeepaliveUnknownRefreshExpiryKeepsLegacyBehavior(t *testing.T) {
	var hits int64
	srv := rtTestServer(&hits)
	defer srv.Close()

	// RefreshExpiresAt 未知（旧 auth 文件）→ 判据只看 AT，行为与改造前一致。
	s, a := rtTestScheduler(t, srv, 3, 40*24*time.Hour, 0)
	if a.RefreshExpiresAt != 0 {
		t.Fatalf("前置条件错：RefreshExpiresAt 应为 0")
	}
	s.runKeepalive(triggerSchedule)
	if got := atomic.LoadInt64(&hits); got != 0 {
		t.Fatalf("RT 未知时不该因 RT 触发刷新，上游被打了 %d 次", got)
	}
}

func TestKeepaliveOnlyFilterLimitsToGivenUIDs(t *testing.T) {
	var hits int64
	srv := rtTestServer(&hits)
	defer srv.Close()

	p := pool.New("")
	for _, uid := range []string{"u1", "u2", "u3"} {
		p.Add(&auth.Auth{UID: uid, AccessToken: "at-" + uid, RefreshToken: "rt-" + uid,
			ExpiresAt: time.Now().Add(40 * 24 * time.Hour).Unix()})
	}
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up, KeepaliveRefreshWithinDays: 3})

	// 手动触发 + 指定 uid：只该动那两个号（采样用），其余记 skipped。
	s.RunKeepaliveNow("u1", " u3 ")

	if got := atomic.LoadInt64(&hits); got != 2 {
		t.Fatalf("uids 过滤失效：上游被打了 %d 次（期望 2）", got)
	}
	r := s.Ledger().Runs()["keepalive"]
	if r.Total != 2 || r.Skipped != 1 {
		t.Fatalf("台账 total=%d skipped=%d 期望 2/1", r.Total, r.Skipped)
	}
}

// TestRefreshStoresRefreshExpiresIn 端到端：refresh 响应里的 refreshExpiresIn 必须
// 落进 auth.RefreshExpiresAt（≈ now+30d），expiresIn 落进 ExpiresAt（≈ now+28d）。
func TestRefreshStoresRefreshExpiresIn(t *testing.T) {
	var hits int64
	srv := rtTestServer(&hits)
	defer srv.Close()

	s, a := rtTestScheduler(t, srv, 3, 40*24*time.Hour, 20*24*time.Hour)
	if err := s.cfg.Upstream.RefreshToken(a); err != nil {
		t.Fatalf("RefreshToken: %v", err)
	}
	now := time.Now().Unix()
	if got := a.RefreshExpiresAtValue(); got < now+29*86400 || got > now+31*86400 {
		t.Fatalf("RefreshExpiresAt=%d 不在 now+30d 附近", got)
	}
	if got := a.ExpiresAtValue(); got < now+27*86400 || got > now+29*86400 {
		t.Fatalf("ExpiresAt=%d 不在 now+28d 附近", got)
	}
	// 刷新时刻必须落盘：保活的「距上次刷新约 24h」判据全靠它。
	if got := a.LastRefreshAtValue(); got < now-120 || got > now+120 {
		t.Fatalf("LastRefreshAt=%d 不是刚刷新的时刻", got)
	}
}
