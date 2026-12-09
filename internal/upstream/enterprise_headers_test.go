package upstream

import (
	"net/http"
	"testing"

	"workbuddy2api/internal/auth"
)

// TestInjectEnterpriseHeaders 企业目录头的两个边界：
//  1. 企业席位账号 → 同时带 X-Enterprise-Id 与 X-Tenant-Id（/v3/config 靠它切企业视图，
//     缺一个就拿不到 glm-5.3-flashx 那批）；
//  2. 个人账号 → 一个都不发（上游对 token 与企业头不匹配的请求直接 403）。
func TestInjectEnterpriseHeaders(t *testing.T) {
	c := &Client{}

	req, _ := http.NewRequest(http.MethodGet, "https://example.com/v3/config", nil)
	c.injectEnterpriseHeaders(req, &auth.Auth{UID: "u1", EnterpriseID: "ent-1"})
	if got := req.Header.Get("X-Enterprise-Id"); got != "ent-1" {
		t.Errorf("X-Enterprise-Id=%q want ent-1", got)
	}
	if got := req.Header.Get("X-Tenant-Id"); got != "ent-1" {
		t.Errorf("X-Tenant-Id=%q want ent-1", got)
	}
	// X-User-Id 必须同发：只发企业头时上游回 200 + data.models=null 的空壳。
	if got := req.Header.Get("X-User-Id"); got != "u1" {
		t.Errorf("X-User-Id=%q want u1（缺它与企业头搭配会拿到空壳目录）", got)
	}

	req2, _ := http.NewRequest(http.MethodGet, "https://example.com/v3/config", nil)
	c.injectEnterpriseHeaders(req2, &auth.Auth{UID: "u2"})
	if got := req2.Header.Get("X-Enterprise-Id"); got != "" {
		t.Errorf("个人号不应带 X-Enterprise-Id，got %q", got)
	}
	if got := req2.Header.Get("X-Tenant-Id"); got != "" {
		t.Errorf("个人号不应带 X-Tenant-Id，got %q", got)
	}
	if got := req2.Header.Get("X-User-Id"); got != "" {
		t.Errorf("个人号不应被这个 helper 加 X-User-Id，got %q", got)
	}

	// nil 账号安全（探测路径可能在池空时被调用）。
	req3, _ := http.NewRequest(http.MethodGet, "https://example.com/v3/config", nil)
	c.injectEnterpriseHeaders(req3, nil)
	if got := req3.Header.Get("X-Enterprise-Id"); got != "" {
		t.Errorf("nil 账号不应带头，got %q", got)
	}
}
