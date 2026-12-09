// 企业席位账号的活动任务门控。
//
// 上游对挂着企业/团队（auth 文件 account.enterpriseId 非空）的账号，一切「个人
// 活动」接口都回 10001「企业账号不支持该操作」：签到（daily-checkin）、猫猫旅行、
// 对话活跃上报（/v2/report）都在内。这类账号的额度走企业月度配额接口
// get-enterprise-user-usage（见 internal/upstream/enterprise_usage.go），不吃积分
// 包与这些活动。
//
// 所以这些任务里直接跳过，既不白打上游、也不让签到回执每天刷出一条 fail。
//
// 不适用：token 保活（keepalive）—— 企业号同样要续期 token，不能跳；余额刷新
// 也照常（CheckinAll 里企业号只跳过 daily-checkin，仍会查余额写回 credits）。
package scheduler

import "workbuddy2api/internal/auth"

// isEnterpriseAccount 判定是否企业席位账号（account.enterpriseId 非空）。
// nil 安全；空 EnterpriseID 的个人号一律返回 false，行为与引入前完全一致。
func isEnterpriseAccount(a *auth.Auth) bool {
	return a != nil && a.EnterpriseID != ""
}
