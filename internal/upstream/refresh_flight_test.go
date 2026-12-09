package upstream

// refresh_flight_test.go single-flight 与磁盘采纳两条保护的回归测试。
//
// 背景：上游 refreshToken 一次性轮换，并发刷新 = RT 重放 = 12153 整条链作废。
// 这两个用例分别锁住「同进程并发只打一次上游」和「跨进程先采纳磁盘新值」。

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

const refreshOKBody = `{"code":0,"msg":"OK","data":{"accessToken":"at-new","refreshToken":"rt-new","expiresIn":3600}}`

func newRefreshTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := New()
	c.ChatBaseCN = srv.URL
	return c
}

// TestRefreshTokenSingleFlight 4 个 goroutine 同时刷新同一个账号，上游只应被调用一次。
func TestRefreshTokenSingleFlight(t *testing.T) {
	var calls int32
	c := newRefreshTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		time.Sleep(50 * time.Millisecond) // 撑开窗口，让其余 goroutine 撞上在途 flight
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, refreshOKBody)
	})

	a := &auth.Auth{UID: "u-single-flight", AccessToken: "at-old", RefreshToken: "rt-old"}
	errs := make([]error, 4)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = c.RefreshToken(a)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d 刷新失败: %v", i, err)
		}
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("上游 refresh 被调用 %d 次，期望 1 次（single-flight 失效 = RT 重放风险）", got)
	}
	if got := a.AccessTokenValue(); got != "at-new" {
		t.Fatalf("accessToken = %q，期望 at-new", got)
	}
	if got := a.RefreshTokenValue(); got != "rt-new" {
		t.Fatalf("refreshToken = %q，期望 rt-new", got)
	}
}

// TestRefreshTokenAdoptsDiskToken 内存里的 RT 是旧值、磁盘已被另一进程轮换时，
// 刷新必须用磁盘上那个新 RT 出站（否则就是把已作废的 RT 再送一遍）。
func TestRefreshTokenAdoptsDiskToken(t *testing.T) {
	gotRT := make(chan string, 1)
	c := newRefreshTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case gotRT <- r.Header.Get("X-Refresh-Token"):
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, refreshOKBody)
	})

	dir := t.TempDir()
	fp := filepath.Join(dir, "workbuddy-u-disk.json")
	disk := `{"account":{"uid":"u-disk","nickname":"disk"},"auth":{"accessToken":"at-disk","refreshToken":"rt-disk","expiresAt":4102444800,"domain":"www.codebuddy.cn","realm":"cn"}}`
	if err := os.WriteFile(fp, []byte(disk), 0o600); err != nil {
		t.Fatalf("写测试 auth 文件失败: %v", err)
	}

	// 内存里是过期/被替换前的旧 RT，磁盘是另一进程轮换后的新 RT
	a := &auth.Auth{UID: "u-disk", AccessToken: "at-stale", RefreshToken: "rt-stale", FilePath: fp}
	if err := c.RefreshToken(a); err != nil {
		t.Fatalf("refresh 失败: %v", err)
	}

	select {
	case sent := <-gotRT:
		if sent != "rt-disk" {
			t.Fatalf("出站用了 %q，期望采纳磁盘的 rt-disk（没回读磁盘 = 会撞 12153）", sent)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("上游 refresh 未被调用")
	}
	if got := a.RefreshTokenValue(); got != "rt-new" {
		t.Fatalf("刷新后 refreshToken = %q，期望 rt-new", got)
	}
}
