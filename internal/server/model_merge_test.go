package server

import (
	"testing"

	"workbuddy2api/internal/upstream"
)

// TestMergeModelInfos 个人视图 + 企业视图的并集契约：
//   - primary 优先，重复 ID 只留第一条（保留个人视图的字段值）；
//   - extra 独有的条目追加在尾部（企业视图的 glm-5.3-flashx 等凭这条进来）；
//   - 空 ID 丢弃，不产生空条目。
func TestMergeModelInfos(t *testing.T) {
	primary := []upstream.ModelInfo{
		{ID: "glm-5.3", MaxTokens: 64000},
		{ID: "", MaxTokens: 1},
		{ID: "wb-lite"},
	}
	extra := []upstream.ModelInfo{
		{ID: "glm-5.3", MaxTokens: 48000}, // 重复 → 保留 primary 的 64000
		{ID: "glm-5.3-flashx", MaxTokens: 131072},
		{ID: "glm-5.2-aicc"},
	}
	got := mergeModelInfos(primary, extra)
	wantOrder := []string{"glm-5.3", "wb-lite", "glm-5.3-flashx", "glm-5.2-aicc"}
	if len(got) != len(wantOrder) {
		t.Fatalf("len=%d want %d (%+v)", len(got), len(wantOrder), got)
	}
	for i, id := range wantOrder {
		if got[i].ID != id {
			t.Errorf("第 %d 条=%q want %q", i, got[i].ID, id)
		}
	}
	if got[0].MaxTokens != 64000 {
		t.Errorf("重复 ID 应保留 primary 的 MaxTokens，got %d", got[0].MaxTokens)
	}
	// 全空输入不返回 nil 之外的空条目；nil 输入安全。
	if out := mergeModelInfos(nil, nil); len(out) != 0 {
		t.Errorf("空输入应得空输出，got %+v", out)
	}
}
