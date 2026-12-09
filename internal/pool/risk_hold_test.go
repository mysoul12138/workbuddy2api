package pool

// risk_hold_test.go 「风控连坐暂停」回归测试：11140 命中后整池不派发，
// 到期自动恢复，手动可解除，0 时长等于关闭。

import (
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

func TestRiskHoldBlocksPicks(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})

	if got := p.AvailableUIDs(); len(got) != 2 {
		t.Fatalf("暂停前 AvailableUIDs=%v want 两个账号", got)
	}

	until := p.NoteRiskHold(30*time.Minute, "11140 request illegal")
	if !time.Now().Before(until) {
		t.Fatalf("NoteRiskHold 返回的截止时刻不在未来: %v", until)
	}

	// 暂停期间：普通选号与粘性直取都必须返回空（否则换号继续打同一设备 = 连坐）。
	if got := p.AvailableUIDs(); len(got) != 0 {
		t.Errorf("暂停期间 AvailableUIDs=%v want 空", got)
	}
	if a := p.PickByUIDForModel("u1", "deepseek-v4.1-flash"); a != nil {
		t.Errorf("暂停期间粘性命中仍放行账号 %q", a.UID)
	}
	if u, reason := p.RiskHold(); u.IsZero() || reason == "" {
		t.Errorf("RiskHold()=(%v,%q) want 截止时刻与原因", u, reason)
	}

	// 手动解除后恢复派发。
	p.ClearRiskHold()
	if got := p.AvailableUIDs(); len(got) != 2 {
		t.Errorf("解除后 AvailableUIDs=%v want 两个账号", got)
	}
	if u, _ := p.RiskHold(); !u.IsZero() {
		t.Errorf("解除后 RiskHold()=%v want 零值", u)
	}
}

func TestRiskHoldExpiresAndDisabledByZero(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})

	// 短窗口到期后自动恢复（不做探活，纯时间判据）。
	p.NoteRiskHold(20*time.Millisecond, "short")
	if got := p.AvailableUIDs(); len(got) != 0 {
		t.Fatalf("暂停期间应无候选，got=%v", got)
	}
	time.Sleep(30 * time.Millisecond)
	if got := p.AvailableUIDs(); len(got) != 1 {
		t.Errorf("暂停到期后 AvailableUIDs=%v want [u1]", got)
	}

	// d<=0 = 该功能关闭：不进入暂停。
	if u := p.NoteRiskHold(0, "off"); !u.IsZero() {
		t.Errorf("NoteRiskHold(0) 返回 %v，want 零值（关闭）", u)
	}
	if got := p.AvailableUIDs(); len(got) != 1 {
		t.Errorf("关闭态 AvailableUIDs=%v want [u1]", got)
	}
}
