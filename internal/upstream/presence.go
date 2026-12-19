// presence.go 对齐官方 WorkBuddy.app 5.13.2 SessionPresenceService 与刷新后账号快照：
//   - POST {chatBase}/v2/plugin/auth/sessions/report   （每账号+设备仅报一次，带 X-Device-Id / X-Channel-Device-Id / X-Device-Name）
//   - POST {chatBase}/v2/plugin/auth/sessions/heartbeat（按服务端返回 next_heartbeat_seconds 续期，CN/global 实测均 200，~3600s）
//   - GET  {chatBase}/v2/plugin/accounts               （refreshSession 成功后官方立即拉取的账号快照）
//
// 多账号反关联约束：严禁多号共用本机真实 ~/.workbuddy/device-id 或电脑名。
// 本文件按 uid + 固定盐确定性派生 UUIDv4 形态设备 ID 与通用主机名，跨重启恒定且账号间互异。
package upstream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"workbuddy2api/internal/auth"
)

const (
	sessionReportPath    = "/v2/plugin/auth/sessions/report"
	sessionHeartbeatPath = "/v2/plugin/auth/sessions/heartbeat"
	accountsSnapshotPath = "/v2/plugin/accounts"

	// 对齐官方 5.13.2 main/connector-harness-marketplace.js 的 ps=15e3。
	presenceIOTimeout = 15 * time.Second
	// 对齐官方 5.13.2 main/server.js 的 HJ=64。
	deviceNameMaxRunes = 64
)

// AccountSnapshotItem 上游 /v2/plugin/accounts 返回的单账号摘要（仅保留元数据，不含令牌）。
type AccountSnapshotItem struct {
	UID          string `json:"uid"`
	Nickname     string `json:"nickname"`
	EnterpriseID string `json:"enterpriseId"`
	Type         string `json:"type"`
	LastLogin    bool   `json:"lastLogin"`
}

// DeriveAccountDeviceID 按 uid 确定性派生 UUIDv4 形态的设备 ID（对齐官方 device-id 文件格式）。
// 跨重启恒定、账号间互异，避免多号共用宿主真实 device-id 触发关联风控。
func DeriveAccountDeviceID(uid string) string {
	sum := sha256.Sum256([]byte("wb2a:device:" + uid))
	// 设置 UUIDv4 version (0x4x) 与 RFC 4122 variant (0xax)，确保格式与官方 randomUUID() 一致。
	sum[6] = (sum[6] & 0x0f) | 0x40
	sum[8] = (sum[8] & 0x3f) | 0x80
	hx := hex.EncodeToString(sum[:16])
	return hx[0:8] + "-" + hx[8:12] + "-" + hx[12:16] + "-" + hx[16:20] + "-" + hx[20:32]
}

// DeriveAccountDeviceName 按 uid 确定性派生通用设备名（不含宿主用户名或机器名）。
func DeriveAccountDeviceName(uid string) string {
	sum := sha256.Sum256([]byte("wb2a:device:" + uid))
	return "MacBook-" + hex.EncodeToString(sum[:3])
}

// encodeDeviceNameHeader 对齐官方 encodeDeviceNameHeader：去空白、截断 64 runes、URL 编码。
func encodeDeviceNameHeader(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	runes := []rune(trimmed)
	if len(runes) > deviceNameMaxRunes {
		runes = runes[:deviceNameMaxRunes]
	}
	return url.QueryEscape(string(runes))
}

// presenceCommonHeaders 构造官方 SessionPresenceService 请求头（不含设备上报三件套）。
func (c *Client) presenceCommonHeaders(req *http.Request, a *auth.Auth) {
	if at := a.AccessTokenValue(); at != "" {
		req.Header.Set("Authorization", "Bearer "+at)
	}
	if d := a.DomainValue(); d != "" {
		req.Header.Set("X-Domain", d)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", c.userAgent(a))
}

// SessionReport 调用 POST {chatBase}/v2/plugin/auth/sessions/report。
// 返回 accepted（官方 reportAccepted：HTTP 2xx 且 code 缺失或为 0）与错误。
func (c *Client) SessionReport(ctx context.Context, a *auth.Auth, deviceID, deviceName string) (bool, error) {
	if a == nil || strings.TrimSpace(a.AccessTokenValue()) == "" {
		return false, fmt.Errorf("no accessToken")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, presenceIOTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.chatBase(a)+sessionReportPath, nil)
	if err != nil {
		return false, err
	}
	c.presenceCommonHeaders(req, a)
	if id := strings.TrimSpace(deviceID); id != "" {
		req.Header.Set("X-Device-Id", id)
		req.Header.Set("X-Channel-Device-Id", id)
	}
	if enc := encodeDeviceNameHeader(deviceName); enc != "" {
		req.Header.Set("X-Device-Name", enc)
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return false, fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode >= 400 {
		return false, &Error{
			Kind:   Classify(resp.StatusCode, string(raw)),
			Status: resp.StatusCode,
			Msg:    truncate(string(raw), 200) + authHint(resp.Header),
		}
	}
	return reportAccepted(raw), nil
}

// reportAccepted 对齐官方 reportAccepted：非对象或无 code 字段视为 true，有 code 则须为 0。
func reportAccepted(raw []byte) bool {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return true
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return true
	}
	codeRaw, has := obj["code"]
	if !has {
		return true
	}
	var code int
	if err := json.Unmarshal(codeRaw, &code); err != nil {
		return false
	}
	return code == 0
}

// SessionHeartbeat 调用 POST {chatBase}/v2/plugin/auth/sessions/heartbeat。
// 返回服务端建议的 next_heartbeat_seconds（<=0 表示未提供，由调用方回落默认 30s）。
func (c *Client) SessionHeartbeat(ctx context.Context, a *auth.Auth) (int, error) {
	if a == nil || strings.TrimSpace(a.AccessTokenValue()) == "" {
		return 0, fmt.Errorf("no accessToken")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, presenceIOTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.chatBase(a)+sessionHeartbeatPath, nil)
	if err != nil {
		return 0, err
	}
	c.presenceCommonHeaders(req, a)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode >= 400 {
		return 0, &Error{
			Kind:   Classify(resp.StatusCode, string(raw)),
			Status: resp.StatusCode,
			Msg:    truncate(string(raw), 200) + authHint(resp.Header),
		}
	}
	return parseNextHeartbeatSeconds(raw), nil
}

// parseNextHeartbeatSeconds 对齐官方 readNextHeartbeatSeconds：
// 同时兼容顶层 next_heartbeat_seconds 与 data.next_heartbeat_seconds。
func parseNextHeartbeatSeconds(raw []byte) int {
	var body struct {
		Next int `json:"next_heartbeat_seconds"`
		Data struct {
			Next int `json:"next_heartbeat_seconds"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return 0
	}
	if body.Next > 0 {
		return body.Next
	}
	if body.Data.Next > 0 {
		return body.Data.Next
	}
	return 0
}

// FetchAccounts 调用 GET {chatBase}/v2/plugin/accounts（对齐官方 refreshSession 后的 getAccountSnapshot）。
// 只读快照，不修改凭证。
func (c *Client) FetchAccounts(ctx context.Context, a *auth.Auth) ([]AccountSnapshotItem, error) {
	if a == nil || strings.TrimSpace(a.AccessTokenValue()) == "" {
		return nil, fmt.Errorf("no accessToken")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, presenceIOTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.chatBase(a)+accountsSnapshotPath, nil)
	if err != nil {
		return nil, err
	}
	c.presenceCommonHeaders(req, a)
	if a.EnterpriseID != "" {
		req.Header.Set("X-Enterprise-Id", a.EnterpriseID)
	}
	injectTraceHeaders(req, "")

	data, err := c.doJSON(req)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Accounts []AccountSnapshotItem `json:"accounts"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("parse accounts snapshot: %w", err)
	}
	return payload.Accounts, nil
}
