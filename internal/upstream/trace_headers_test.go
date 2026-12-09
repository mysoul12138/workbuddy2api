package upstream

import (
	"regexp"
	"strings"
	"testing"

	"workbuddy2api/internal/auth"
)

// 出站指纹对齐官方 WorkBuddy 5.12.3 客户端（证据：本机 /Applications/WorkBuddy.app
// 的 app.asar 里 applyTraceHeaders / CU 默认头组 / buildVlmGatewayHeaders）。
//
// 为什么值得单测锁死：这些都是**只影响出站长相、不影响功能**的字段，一旦被后续
// 重构顺手删掉或改名，本地测试全绿、线上也不会报错，只有上游能看出来——只有测试
// 能守住它们。

var (
	reTraceparent = regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-01$`)
	reB3          = regexp.MustCompile(`^[0-9a-f]{32}-[0-9a-f]{16}-1-[0-9a-f]{16}$`)
	reHex16       = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

func TestChatHeadersTraceFamilyMatchesOfficialClient(t *testing.T) {
	a := &auth.Auth{AccessToken: "at", UID: "u1", RefreshToken: "rt"}
	h := chatHeadersReq(t, &Client{}, a, "")

	if got := h.Get("traceparent"); !reTraceparent.MatchString(got) {
		t.Errorf("traceparent = %q，期望 00-<32hex>-<16hex>-01", got)
	}
	if got := h.Get("b3"); !reB3.MatchString(got) {
		t.Errorf("b3 = %q，期望 <32hex>-<16hex>-1-<16hex>", got)
	}
	if got := h.Get("X-B3-ParentSpanId"); !reHex16.MatchString(got) {
		t.Errorf("X-B3-ParentSpanId = %q，期望 16 hex", got)
	}
	// traceparent / b3 / X-B3-* 必须描述同一条 trace：三处的 traceid 与 spanid 一致。
	tp := strings.Split(h.Get("traceparent"), "-")
	b3 := strings.Split(h.Get("b3"), "-")
	if len(tp) != 4 || len(b3) != 4 {
		t.Fatalf("traceparent/b3 段数异常: %q / %q", h.Get("traceparent"), h.Get("b3"))
	}
	if tp[1] != b3[0] || tp[2] != b3[1] {
		t.Errorf("trace/span 不一致: traceparent=%v b3=%v", tp, b3)
	}
	if b3[3] != h.Get("X-B3-ParentSpanId") {
		t.Errorf("b3 的 parent 段 %q != X-B3-ParentSpanId %q", b3[3], h.Get("X-B3-ParentSpanId"))
	}
	if h.Get("X-B3-TraceId") != b3[0] {
		t.Errorf("X-B3-TraceId 与 b3 trace 不一致")
	}
	if h.Get("X-B3-SpanId") != b3[1] {
		t.Errorf("X-B3-SpanId 与 b3 span 不一致")
	}
}

func TestChatHeadersOfficialAttributionExtras(t *testing.T) {
	a := &auth.Auth{AccessToken: "at", UID: "u1"}
	h := chatHeadersReq(t, &Client{}, a, "")

	for hdr, want := range map[string]string{
		"X-Private-Data": "true",
		"X-Agent-Intent": "craft",
	} {
		if got := h.Get(hdr); got != want {
			t.Errorf("%s = %q want %q（官方客户端 CU 默认头组）", hdr, got, want)
		}
	}
}

func TestDefaultUserAgentMatchesOfficialShape(t *testing.T) {
	c := &Client{}
	got := c.userAgent(&auth.Auth{AccessToken: "at", UID: "u1"})
	// 官方形态：`WorkBuddy/<ver> WorkBuddy/<ver> CLI/<cli>`（第二段就是 WorkBuddy，
	// 不是平台名——真机永远不会出现 macOS/ 或 Windows/ 这样的段）。
	want := "WorkBuddy/" + defaultClientVersion + " WorkBuddy/" + defaultClientVersion + " CLI/" + defaultCliVersion
	if got != want {
		t.Errorf("UA = %q want %q", got, want)
	}
	if strings.Contains(got, "macOS/") || strings.Contains(got, "Windows/") {
		t.Errorf("UA 里出现平台名段: %q", got)
	}
}
