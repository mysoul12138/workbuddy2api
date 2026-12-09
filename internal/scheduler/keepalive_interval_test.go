package scheduler

import (
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

// 保活节奏对齐官方客户端：**距上次刷新约 24h（+抖动）就刷**，不是攒到临期。
// 这三条测试立的就是这个语义，外加「临期优先于间隔」的兜底。

func intervalTestScheduler(t *testing.T, srv *httptest.Server, withinDays, minInterval, jitter int, lastRefresh time.Duration, atIn, rtIn time.Duration) *Scheduler {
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
	if lastRefresh != 0 {
		a.LastRefreshAt = time.Now().Add(-lastRefresh).Unix()
	}
	p.Add(a)
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	return New(Config{
		Pool: p, Upstream: up,
		KeepaliveRefreshWithinDays: withinDays,
		KeepaliveMinIntervalHours:  minInterval,
		KeepaliveJitterMinutes:     jitter,
	})
}

func TestKeepaliveIntervalGateSkipsRecentRefresh(t *testing.T) {
	var hits int64
	srv := rtTestServer(&hits)
	defer srv.Close()

	// 1 小时前刚刷过，AT/RT 都还有 40/25 天 → 间隔没到，不该再轮换一次 RT。
	s := intervalTestScheduler(t, srv, 3, 20, 0, time.Hour, 40*24*time.Hour, 25*24*time.Hour)
	s.runKeepalive(triggerSchedule)

	if got := atomic.LoadInt64(&hits); got != 0 {
		t.Fatalf("间隔内不该刷新，上游被打了 %d 次", got)
	}
	if r := s.Ledger().Runs()["keepalive"]; r.Skipped != 1 {
		t.Fatalf("应记 skipped=1，实得 %d", r.Skipped)
	}
}

func TestKeepaliveIntervalGateRefreshesAfterInterval(t *testing.T) {
	var hits int64
	srv := rtTestServer(&hits)
	defer srv.Close()

	// 25 小时前刷过 → 到点，按官方节奏再刷一次（即使离到期还很远）。
	s := intervalTestScheduler(t, srv, 3, 20, 0, 25*time.Hour, 40*24*time.Hour, 25*24*time.Hour)
	s.runKeepalive(triggerSchedule)

	if got := atomic.LoadInt64(&hits); got != 1 {
		t.Fatalf("超过间隔应刷新，上游被打了 %d 次（期望 1）", got)
	}
	if r := s.Ledger().Runs()["keepalive"]; r.Total != 1 {
		t.Fatalf("台账 total=%d 期望 1", r.Total)
	}
}

func TestKeepaliveNearExpiryOverridesInterval(t *testing.T) {
	var hits int64
	srv := rtTestServer(&hits)
	defer srv.Close()

	// 1 小时前刚刷过（间隔没到），但 AT 只剩 1 天（落在 3 天窗口内）→ 必须刷。
	s := intervalTestScheduler(t, srv, 3, 20, 0, time.Hour, 24*time.Hour, 25*24*time.Hour)
	s.runKeepalive(triggerSchedule)

	if got := atomic.LoadInt64(&hits); got != 1 {
		t.Fatalf("临期必须优先于间隔，上游被打了 %d 次（期望 1）", got)
	}
}

func TestKeepaliveZeroIntervalKeepsNearExpiryOnlyBehavior(t *testing.T) {
	var hits int64
	srv := rtTestServer(&hits)
	defer srv.Close()

	// MinInterval=0 = 关闭间隔判据（回滚开关）：25 小时前刷过但离到期很远 → 跳过，
	// 与改造前的「只在临期才刷」完全一致。
	s := intervalTestScheduler(t, srv, 3, 0, 0, 25*time.Hour, 40*24*time.Hour, 25*24*time.Hour)
	s.runKeepalive(triggerSchedule)

	if got := atomic.LoadInt64(&hits); got != 0 {
		t.Fatalf("关闭间隔判据时不该刷新，上游被打了 %d 次", got)
	}
}

func TestKeepaliveIntervalJitterBounds(t *testing.T) {
	s := New(Config{KeepaliveMinIntervalHours: 20, KeepaliveJitterMinutes: 15})
	now := time.Now()
	lo, hi := 20*time.Hour, 20*time.Hour+15*time.Minute
	for _, uid := range []string{"u1", "u2", "echo-7s-uid", "45036ccc-xxxx"} {
		d := s.keepaliveInterval(uid, now)
		if d < lo || d > hi {
			t.Errorf("uid=%s interval=%v 超出 [%v, %v]", uid, d, lo, hi)
		}
		// 同日同号必须稳定（否则会出现「这次跳过、下次又刷」的抖动）
		if d2 := s.keepaliveInterval(uid, now); d2 != d {
			t.Errorf("uid=%s 同日两次算出不同阈值 %v vs %v", uid, d, d2)
		}
	}
}
