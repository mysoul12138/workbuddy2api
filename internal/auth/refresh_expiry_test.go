package auth

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// RT 有自己的寿命：上游 refresh 响应带 refreshExpiresIn（CN 实测 2592000 = 30 天），
// 而 access token 是 2419200 = 28 天。以前只存 AT 的 expiresAt，「AT 临期才刷」的
// 策略会把 RT 放到只剩个位数天，网关停摆几天就直接过期。这一组测试锁住三件事：
// 落盘能往返、未知（0）时退回旧行为、RT 进入窗口时判据为真。

func TestParseAndSaveRefreshExpiresAt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.json")

	// 扁平形（手写/旧版）带 refreshExpiresAt
	flat := `{"accessToken":"at","refreshToken":"rt","expiresAt":100,"refreshExpiresAt":200,"uid":"u1"}`
	a, err := Parse([]byte(flat))
	if err != nil {
		t.Fatalf("Parse flat: %v", err)
	}
	if a.RefreshExpiresAt != 200 {
		t.Fatalf("flat refreshExpiresAt = %d want 200", a.RefreshExpiresAt)
	}

	// 嵌套形（插件 OAuth 输出）带 refreshExpiresAt
	nested := `{"auth":{"accessToken":"at","refreshToken":"rt","expiresAt":100,"refreshExpiresAt":300},"account":{"uid":"u1"}}`
	b, err := Parse([]byte(nested))
	if err != nil {
		t.Fatalf("Parse nested: %v", err)
	}
	if b.RefreshExpiresAt != 300 {
		t.Fatalf("nested refreshExpiresAt = %d want 300", b.RefreshExpiresAt)
	}

	// 写回后重新解析仍能看到（SaveAtomic 是固定字段集整体重写，漏写等于把键删掉）
	b.FilePath = path
	if err := b.SaveAtomic(); err != nil {
		t.Fatalf("SaveAtomic: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	c, err := Parse(raw)
	if err != nil {
		t.Fatalf("re-parse: %v", err)
	}
	if c.RefreshExpiresAt != 300 {
		t.Fatalf("落盘往返丢了 refreshExpiresAt: %d", c.RefreshExpiresAt)
	}
}

func TestSaveOmitsUnknownRefreshExpiry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.json")
	a := &Auth{AccessToken: "at", RefreshToken: "rt", ExpiresAt: 100, UID: "u1", FilePath: path}
	if err := a.SaveAtomic(); err != nil {
		t.Fatalf("SaveAtomic: %v", err)
	}
	raw, _ := os.ReadFile(path)
	if parsed, err := Parse(raw); err != nil || parsed.RefreshExpiresAt != 0 {
		t.Fatalf("未知 RT 到期时刻不该被写成非 0（parse err=%v val=%d）", err, parsed.RefreshExpiresAt)
	}
}

func TestRefreshNeedsRefresh(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name  string
		rtExp int64
		within time.Duration
		want  bool
	}{
		{"未知（旧文件无该键）恒 false = 退回只看 AT", 0, 3 * 24 * time.Hour, false},
		{"RT 还剩 20 天，3 天窗口内 → false", now.Add(20 * 24 * time.Hour).Unix(), 3 * 24 * time.Hour, false},
		{"RT 只剩 2 天，3 天窗口内 → true", now.Add(2 * 24 * time.Hour).Unix(), 3 * 24 * time.Hour, true},
		{"RT 已过期 → true", now.Add(-time.Hour).Unix(), 3 * 24 * time.Hour, true},
	}
	for _, c := range cases {
		a := &Auth{RefreshExpiresAt: c.rtExp}
		if got := a.RefreshNeedsRefresh(c.within); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestLastRefreshAtRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.json")
	a := &Auth{AccessToken: "at", RefreshToken: "rt", ExpiresAt: 100, UID: "u1", FilePath: path}
	if v := a.LastRefreshAtValue(); v != 0 {
		t.Fatalf("初始 LastRefreshAt = %d want 0", v)
	}
	a.LastRefreshAt = 1799377959
	if err := a.SaveAtomic(); err != nil {
		t.Fatalf("SaveAtomic: %v", err)
	}
	raw, _ := os.ReadFile(path)
	b, err := Parse(raw)
	if err != nil {
		t.Fatalf("re-parse: %v", err)
	}
	if b.LastRefreshAtValue() != 1799377959 {
		t.Fatalf("落盘往返丢了 lastRefreshAt: %d", b.LastRefreshAtValue())
	}
}
