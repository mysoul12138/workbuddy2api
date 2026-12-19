package presence

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

type fakeUpstream struct {
	mu            sync.Mutex
	reports       int
	heartbeats    int
	nextSec       int
	heartbeatErr  error
	reportAccept  bool
	lastDeviceID  string
	lastDeviceStr string
}

func (f *fakeUpstream) SessionReport(_ context.Context, _ *auth.Auth, deviceID, deviceName string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reports++
	f.lastDeviceID = deviceID
	f.lastDeviceStr = deviceName
	return f.reportAccept, nil
}

func (f *fakeUpstream) SessionHeartbeat(_ context.Context, _ *auth.Auth) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.heartbeats++
	return f.nextSec, f.heartbeatErr
}

func TestClampIntervalAndBackoff(t *testing.T) {
	if got := ClampInterval(0); got != 30*time.Second {
		t.Fatalf("ClampInterval(0) = %v", got)
	}
	if got := ClampInterval(3); got != 10*time.Second {
		t.Fatalf("ClampInterval(3) = %v", got)
	}
	if got := ClampInterval(9999); got != 3600*time.Second {
		t.Fatalf("ClampInterval(9999) = %v", got)
	}
	if got := ClampInterval(3567); got != 3567*time.Second {
		t.Fatalf("ClampInterval(3567) = %v", got)
	}
	if got := BackoffDuration(1); got != 30*time.Second {
		t.Fatalf("BackoffDuration(1) = %v", got)
	}
	if got := BackoffDuration(5); got != 300*time.Second {
		t.Fatalf("BackoffDuration(5) = %v", got)
	}
}

func TestReportOncePersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "presence.json")

	p := pool.New("")
	a := &auth.Auth{UID: "u1", Nickname: "one", AccessToken: "at-1"}
	p.Add(a)

	up := &fakeUpstream{reportAccept: true, nextSec: 3600}
	now := time.Unix(1700000000, 0)
	svc := New(Config{
		Pool:         p,
		Upstream:     up,
		MarkerFile:   marker,
		RestoreDelay: time.Millisecond,
		Now:          func() time.Time { return now },
	})
	svc.syncAccounts(now)
	svc.tickOne(context.Background(), "u1")

	if up.reports != 1 || up.heartbeats != 1 {
		t.Fatalf("first run: reports=%d heartbeats=%d want 1/1", up.reports, up.heartbeats)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("marker file missing: %v", err)
	}

	// 模拟进程重启：重新读取 marker，不应再重复 report。
	svc2 := New(Config{
		Pool:         p,
		Upstream:     up,
		MarkerFile:   marker,
		RestoreDelay: time.Millisecond,
		Now:          func() time.Time { return now.Add(time.Hour) },
	})
	svc2.syncAccounts(now.Add(time.Hour))
	svc2.tickOne(context.Background(), "u1")

	if up.reports != 1 || up.heartbeats != 2 {
		t.Fatalf("after restart: reports=%d heartbeats=%d want 1/2", up.reports, up.heartbeats)
	}
}

func TestHeartbeat401PausesUntilTokenRotates(t *testing.T) {
	p := pool.New("")
	a := &auth.Auth{UID: "u1", Nickname: "one", AccessToken: "at-old"}
	p.Add(a)

	up := &fakeUpstream{
		reportAccept: true,
		heartbeatErr: &upstream.Error{Kind: upstream.ErrSessionDead, Status: 401, Msg: "revoked"},
	}
	now := time.Unix(1700000000, 0)
	svc := New(Config{
		Pool:         p,
		Upstream:     up,
		RestoreDelay: time.Millisecond,
		Now:          func() time.Time { return now },
	})
	svc.syncAccounts(now)
	svc.tickOne(context.Background(), "u1")

	snap := svc.Snapshot()
	if len(snap) != 1 || !snap[0].Paused {
		t.Fatalf("expected paused after 401, got %+v", snap)
	}

	// 同一旧 token 下 nextWake 不应再选中该号。
	if uid, _ := svc.nextWake(now.Add(time.Hour)); uid != "" {
		t.Fatalf("paused account should not wake, got %q", uid)
	}

	// 重登换新 token 后应自动恢复。
	a.Lock()
	a.AccessToken = "at-new"
	a.Unlock()
	up.heartbeatErr = nil
	up.nextSec = 1800
	svc.syncAccounts(now.Add(2 * time.Minute))
	snap2 := svc.Snapshot()
	if snap2[0].Paused {
		t.Fatalf("expected resumed after token change, got %+v", snap2)
	}
	svc.tickOne(context.Background(), "u1")
	snap3 := svc.Snapshot()
	if snap3[0].NextIntervalSec != 1800 {
		t.Fatalf("expected next interval 1800, got %d", snap3[0].NextIntervalSec)
	}
}
