// 企业席位账号的「月度配额」取数。
//
// 背景：部分账号挂在企业/团队下（auth 文件 account.enterpriseId 非空，例如
// 「WorkBuddy教育公益版」席位）。这类账号不吃积分包模型 —— 个人积分接口
// /billing/meter/get-user-resource 对它们恒返回 0 套餐（TotalCount=0、
// Accounts=null），于是 /status 的 credits 恒为 0、选号权重恒为 0，面板上看
// 就像「查不到积分」。
//
// 真实额度在另一条端点：POST /billing/meter/get-enterprise-user-usage，凭
// X-Enterprise-Id 头取数，按自然月给配额：
//
//	{"credit": 3.68, "limitNum": 2000,
//	 "cycleStartTime": "2026-11-01 00:00:00",
//	 "cycleEndTime":   "2026-11-30 23:59:59",
//	 "cycleResetTime": "2026-12-01 00:00:00"}
//
// 语义（对照桌面端 app.asar 的 creditsLeft 计算）：limitNum 是本月总额度、
// credit 是已用量、剩余 = limitNum - credit；limitNum = -1 表示不限量。
//
// 本文件只新增取数入口，分派由 UserResourceDetailed / ResourceSummary 开头
// 的 enterprise 分支完成，调用点零改动（保持与上游合并的最小冲突面）。
package upstream

import (
	"encoding/json"
	"fmt"
	"math"

	"workbuddy2api/internal/auth"
)

// 企业用量端点。CN 域单路径 /v2/billing/meter/*；global 域优先无 /v2 前缀，
// 404 时回落 /v2（与 billingMeterPaths 的 realm 定序一致）。
const (
	enterpriseUsagePath   = "/billing/meter/get-enterprise-user-usage"
	enterpriseUsagePathV2 = "/v2/billing/meter/get-enterprise-user-usage"
)

// unlimitedRemain 是不限额账号（limitNum = -1）对外暴露的「剩余额度」。
// 选号权重按 credits 加权，若给 0 会让不限额账号反而最不容易被选中；这里给一个
// 明显高于普通积分包（数千量级）的常量，语义上表达「充裕」，不是真实余额。
const unlimitedRemain int64 = 1000000

// EnterpriseQuota 企业席位账号的月度配额快照。
type EnterpriseQuota struct {
	Limit     int64 // 本月总额度；-1 = 不限量
	Used      int64 // 本月已用
	Unlimited bool  // Limit == -1
	CycleStart string // 周期开始（上游墙钟，UTC+8）
	CycleEnd   string // 周期结束
	CycleReset string // 下次重置时刻
}

// Remain 本月剩余可用额度（不限额返回 unlimitedRemain，见其注释）。
func (q *EnterpriseQuota) Remain() int64 {
	if q == nil {
		return 0
	}
	if q.Unlimited {
		return unlimitedRemain
	}
	r := q.Limit - q.Used
	if r < 0 {
		r = 0
	}
	return r
}

// enterpriseUsageResp 企业用量响应体。
//
// 注意：billingJSON 走 doJSON，已把 {code,msg,data} 信封解掉、只回 data 层，
// 所以这里直接是 data 的字段（别再套一层 Data）。
// limit/used 同时接受 camelCase 与 snake_case：实测 CN 域下发 limitNum/credit，
// 桌面端解析代码读的是 limit_num/used_num，两种命名各接一份，缺哪个都不至于把
// 额度读成 0。
type enterpriseUsageResp struct {
	Credit         float64  `json:"credit"`
	UsedNum        *float64 `json:"used_num"`
	LimitNum       *float64 `json:"limitNum"`
	LimitNumSnake  *float64 `json:"limit_num"`
	CycleStartTime string   `json:"cycleStartTime"`
	CycleEndTime   string   `json:"cycleEndTime"`
	CycleResetTime string   `json:"cycleResetTime"`
}

// EnterpriseQuota 查询企业席位账号的本月配额与已用量。
// 账号无 enterpriseId 时直接报错（调用方只在 enterpriseId 非空时进入）。
func (c *Client) EnterpriseQuota(a *auth.Auth) (*EnterpriseQuota, error) {
	if a == nil || a.EnterpriseID == "" {
		return nil, fmt.Errorf("enterprise usage: 账号无 enterpriseId")
	}
	paths := []string{enterpriseUsagePathV2}
	if c.globalOn(a) {
		paths = []string{enterpriseUsagePath, enterpriseUsagePathV2}
	}
	// 端点不收业务参数，但要求 POST（GET 走 405）。
	data, err := c.billingMeterJSON(a, paths, "POST", map[string]any{})
	if err != nil {
		return nil, err
	}
	var resp enterpriseUsageResp
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("enterprise usage parse: %w", err)
	}
	// limit 缺两套命名 = 不是配额账号，交给调用方回落个人积分链路。
	limitRaw := resp.LimitNum
	if resp.LimitNumSnake != nil {
		limitRaw = resp.LimitNumSnake
	}
	if limitRaw == nil {
		return nil, fmt.Errorf("enterprise usage: 响应缺 limitNum/limit_num")
	}
	usedRaw := resp.Credit
	if resp.UsedNum != nil {
		usedRaw = *resp.UsedNum
	}
	q := &EnterpriseQuota{
		Limit:      int64(math.Round(*limitRaw)),
		Used:       int64(math.Round(usedRaw)),
		CycleStart: resp.CycleStartTime,
		CycleEnd:   resp.CycleEndTime,
		CycleReset: resp.CycleResetTime,
	}
	q.Unlimited = q.Limit == -1
	return q, nil
}

// EnterpriseRemain 只要剩余额度的便利入口（UserResourceDetailed 用）。
func (c *Client) EnterpriseRemain(a *auth.Auth) (int64, error) {
	q, err := c.EnterpriseQuota(a)
	if err != nil {
		return 0, err
	}
	return q.Remain(), nil
}
