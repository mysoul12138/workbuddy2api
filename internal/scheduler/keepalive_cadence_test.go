package scheduler

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

// 用户最担心的场景：`keepalive_hours=[10,22]` 之后，晚上 22:00 刷过一轮，
// 第二天 10:00 会不会又刷一遍（等于一天轮换两次 RT）。
//
// 答案取决于间隔阈值：20h + 抖动（≤15min）**大于**两个槽位的间距 12h，所以
// 22:00 → 次日 10:00 必然落在「未到间隔」，会被跳过；要等到次日 22:00（满 24h）
// 才再刷。这条测试把这个节奏逐跳走一遍。

func TestKeepaliveTwoSlotCadenceNoDoubleRefresh(t *testing.T) {
	cases := []struct {
		name    string
		lastAgo time.Duration // 0 = 该号还没有 lastRefreshAt（首次）
		want    int64
	}{
		{"首次（无 lastRefreshAt）→ 建基线", 0, 1},
		{"次日 10:00（距 22:00 刷完 12h）→ 跳过", 12 * time.Hour, 0},
		{"次日晚 22:00（距上次 24h）→ 刷", 24 * time.Hour, 1},
		{"再次日 10:00（距上次 12h）→ 跳过", 12 * time.Hour, 0},
		{"再次日晚 22:00（距上次 24h）→ 刷", 24 * time.Hour, 1},
	}
	for _, c := range cases {
		var hits int64
		srv := rtTestServer(&hits)
		s := intervalTestScheduler(t, srv, 3, 20, 0, c.lastAgo, 40*24*time.Hour, 25*24*time.Hour)
		s.runKeepalive(triggerSchedule)
		if got := atomic.LoadInt64(&hits); got != c.want {
			t.Errorf("%s：上游被打了 %d 次，期望 %d", c.name, got, c.want)
		}
		srv.Close()
	}
}

// 重启安全：lastRefreshAt 必须真的落到磁盘上——否则进程重启（内存清零）后
// 10:00 那个槽会把「22:00 刚刷过的号」再刷一遍。
func TestKeepaliveLastRefreshPersistsAcrossRestart(t *testing.T) {
	var hits int64
	srv := rtTestServer(&hits)
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "workbuddy-u1.json")
	a := &auth.Auth{
		UID: "u1", AccessToken: "at1", RefreshToken: "rt1",
		ExpiresAt: time.Now().Add(40 * 24 * time.Hour).Unix(),
		FilePath:  path,
	}
	if err := a.SaveAtomic(); err != nil {
		t.Fatalf("初始落盘: %v", err)
	}

	// 第一跳：刷新一次 → lastRefreshAt 写进内存
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	p1 := pool.New("")
	p1.Add(a)
	s1 := New(Config{Pool: p1, Upstream: up, KeepaliveRefreshWithinDays: 3, KeepaliveMinIntervalHours: 20})
	s1.runKeepalive(triggerSchedule)
	if got := atomic.LoadInt64(&hits); got != 1 {
		t.Fatalf("第一跳应刷 1 次，实得 %d", got)
	}

	// 模拟重启：丢掉内存对象，从磁盘重新 Parse（新进程的真实路径）
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读回 auth: %v", err)
	}
	b, err := auth.Parse(raw)
	if err != nil {
		t.Fatalf("重新解析: %v", err)
	}
	if b.LastRefreshAtValue() == 0 {
		t.Fatalf("lastRefreshAt 没落盘：重启后会重复刷新")
	}
	b.FilePath = path

	// 第二跳：重启后立刻再来一轮（相当于同日另一个槽位）→ 必须“0 次”
	p2 := pool.New("")
	p2.Add(b)
	s2 := New(Config{Pool: p2, Upstream: up, KeepaliveRefreshWithinDays: 3, KeepaliveMinIntervalHours: 20})
	s2.runKeepalive(triggerSchedule)
	if got := atomic.LoadInt64(&hits); got != 1 {
		t.Fatalf("重启后同槽位又刷了（累计 %d 次，应为 1）：间隔判据失效", got)
	}
}

// 兜底：即便中间漏了几轮（服务停了两天），到期/间隔任一满足就要补刷，
// 不能因为「刚跨过槽位」而饿死。
func TestKeepaliveCatchesUpAfterLongGap(t *testing.T) {
	var hits int64
	srv := rtTestServer(&hits)
	defer srv.Close()

	s := intervalTestScheduler(t, srv, 3, 20, 0, 50*time.Hour, 40*24*time.Hour, 25*24*time.Hour)
	s.runKeepalive(triggerSchedule)
	if got := atomic.LoadInt64(&hits); got != 1 {
		t.Fatalf("间隔已远超阈值必须补刷，上游被打了 %d 次", got)
	}
	_ = httptest.NewServer
}
