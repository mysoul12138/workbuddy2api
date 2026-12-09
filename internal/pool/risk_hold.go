// risk_hold.go 「风控连坐暂停」：命中 11140（request illegal / 账号存在异常行为）
// 后让整个池子静默一段时间，而不是禁用该号后换下一个号继续打同一个设备。
//
// 为什么需要：11140 是设备/客户端级别的风控标记，不是单个账号的问题。社区复盘
// （一次任务里连续换号打同一设备，7 个号全被封）给出的红线是「看到 11140 立即
// 停手，解封前严禁换号继续打」——换号只会沿设备指纹扩散，最后整池连坐。
//
// 语义边界：
//   - 暂停是整池的（不分 realm / 分组），因为风控标记跟的是设备与出口，不分域；
//   - 只看时间，不做自动探活：到期自然恢复，是否真的解封由后续请求自己验证；
//   - 暂停期间选号一律返回空，调用方按「无可用账号」走末端错误透传（保留上游原文）。
package pool

import (
	"log"
	"time"
)

// NoteRiskHold 触发一次风控连坐暂停：从现在起 d 时间内不派发任何账号。
// 新时长与已有暂停取更晚者（不缩短正在生效的窗口）。d <= 0 表示该功能关闭，
// 直接返回零值。返回本次生效的截止时刻。
func (p *Pool) NoteRiskHold(d time.Duration, reason string) time.Time {
	if p == nil || d <= 0 {
		return time.Time{}
	}
	until := time.Now().Add(d)
	p.mu.Lock()
	if until.After(p.riskHoldUntil) {
		p.riskHoldUntil = until
		p.riskHoldReason = reason
	}
	cur := p.riskHoldUntil
	curReason := p.riskHoldReason
	p.mu.Unlock()
	log.Printf("WARN: [pool] 风控连坐暂停至 %s（%s）——期间不派发任何账号，避免换号继续打同一设备",
		cur.Format("2006-01-02 15:04:05"), curReason)
	return cur
}

// RiskHold 返回当前暂停的截止时刻与原因；未在暂停中返回零值与空串。
func (p *Pool) RiskHold() (time.Time, string) {
	if p == nil {
		return time.Time{}, ""
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !time.Now().Before(p.riskHoldUntil) {
		return time.Time{}, ""
	}
	return p.riskHoldUntil, p.riskHoldReason
}

// ClearRiskHold 手动解除暂停（运维确认风控已过、或误判时用）。
func (p *Pool) ClearRiskHold() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.riskHoldUntil = time.Time{}
	p.riskHoldReason = ""
	p.mu.Unlock()
	log.Printf("[pool] 风控连坐暂停已手动解除")
}

// riskHoldActiveLocked 暂停是否仍在生效。调用方必须已持有 p.mu（读或写）。
func (p *Pool) riskHoldActiveLocked(now time.Time) bool {
	if p == nil {
		return false
	}
	return !p.riskHoldUntil.IsZero() && now.Before(p.riskHoldUntil)
}
