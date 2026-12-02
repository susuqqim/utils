// tool_pairing_dedup_orphan_test.go【生态吸收 2026-11-28】工具配对两处加固的回归用例：
//
//  1. cleanupOrphanToolCalls 对**重复 tool_call_id 的结果**去重（只留第一条）。
//     客户端重放历史 / 合并并行结果时会产出同 id 的两条 role:tool，上游按
//     11148（tool calls and tool results do not match）拒整个请求。
//  2. repackToolResultBlocks 遇到**孤儿结果**（id 不属于本批）时不再 `break`，
//     而是当插入物暂存后移。旧实现一旦 break，本批后续结果就再也得不到重排，
//     仍然被中间物打断 → 11148：孤儿结果把同批的健康结果一起拖下水。
//
// 两条用例都断言「回退即变红」：去掉对应实现后 changed/顺序/数量断言必然失败。
package upstream

import (
	"encoding/json"
	"testing"
)

// TestCleanupOrphanDuplicateResultDropped 同一 tool_call_id 的两条结果：只留第一条。
func TestCleanupOrphanDuplicateResultDropped(t *testing.T) {
	in := msgs(t, `[
{"role":"user","content":"q"},
{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
{"role":"tool","tool_call_id":"c1","content":"first"},
{"role":"tool","tool_call_id":"c1","content":"second"},
{"role":"user","content":"next"}
]`)
	out, changed := cleanupOrphanToolCalls(in)
	if !changed {
		t.Fatal("重复结果应被删除并报告 changed=true")
	}
	assertSummary(t, summarize(out), []string{"user(-)", "assistant(c1)", "tool(c1)", "user(-)"})
	if got, _ := out[2].(map[string]any)["content"].(string); got != "first" {
		t.Fatalf("保留的应是第一条结果（后续重复丢弃），实际 %q", got)
	}
	assertPairingSymmetric(t, out)
}

// TestCleanupOrphanDuplicateResultBetweenBatches 重复结果夹在两批之间：
// 去重不能误伤另一批的健康结果。
func TestCleanupOrphanDuplicateResultBetweenBatches(t *testing.T) {
	in := msgs(t, `[
{"role":"assistant","content":null,"tool_calls":[
{"id":"a1","type":"function","function":{"name":"f","arguments":"{}"}},
{"id":"a2","type":"function","function":{"name":"f","arguments":"{}"}}]},
{"role":"tool","tool_call_id":"a1","content":"r1"},
{"role":"assistant","content":null,"tool_calls":[{"id":"b1","type":"function","function":{"name":"f","arguments":"{}"}}]},
{"role":"tool","tool_call_id":"b1","content":"rb1"},
{"role":"tool","tool_call_id":"a1","content":"r1-dup"}
]`)
	out, changed := cleanupOrphanToolCalls(in)
	if !changed {
		t.Fatal("跨批重复结果应被删除")
	}
	// a1 有结果、a2 无结果 → 按 keepCalls 对称裁剪，a2 的调用一并剔除。
	assertSummary(t, summarize(out), []string{"assistant(a1)", "tool(a1)", "assistant(b1)", "tool(b1)"})
	assertPairingSymmetric(t, out)
}

// TestRepackOrphanResultMovedBehindBatch 孤儿结果夹在同批两条结果中间：
// 健康结果必须被拉成连续，孤儿后移（旧实现在这里 break，r1 会被 orphan 隔开）。
func TestRepackOrphanResultMovedBehindBatch(t *testing.T) {
	in := msgs(t, `[
{"role":"assistant","content":"","tool_calls":[
{"id":"c00","type":"function","function":{"name":"f","arguments":"{}"}},
{"id":"c01","type":"function","function":{"name":"f","arguments":"{}"}}]},
{"role":"tool","tool_call_id":"c00","content":"r0"},
{"role":"tool","tool_call_id":"ghost","content":"orphan"},
{"role":"tool","tool_call_id":"c01","content":"r1"},
{"role":"user","content":"next"}
]`)
	out, changed := repackToolResultBlocks(in)
	if !changed {
		t.Fatal("孤儿结果后移应报告 changed=true")
	}
	want := []string{"assistant", "tool:c00", "tool:c01", "tool:ghost", "user"}
	seq := repackSeqOf(out)
	if len(seq) != len(want) {
		t.Fatalf("消息数不符：got %v want %v", seq, want)
	}
	for i := range want {
		if seq[i] != want[i] {
			t.Fatalf("[%d] = %s want %s（got %v）", i, seq[i], want[i], seq)
		}
	}
	// 注意：此时孤儿仍在结果序列尾部，不能用 assertRepackPairsContiguous
	// （它要求连续段与 want 集合完全相等）。上面的逐位序列断言已覆盖「健康结果相邻」。

	// 后置的孤儿由 cleanup 统一删除，最终出站配对对称、结果连续。
	cleaned, changed := cleanupOrphanToolCalls(out)
	if !changed {
		t.Fatal("孤儿结果应被 cleanup 删除")
	}
	assertSummary(t, summarize(cleaned), []string{"assistant(c00,c01)", "tool(c00)", "tool(c01)", "user(-)"})
	assertRepackPairsContiguous(t, cleaned)
	assertPairingSymmetric(t, cleaned)
}

// TestRepackOrphanResultBeforeAnyResult 孤儿结果出现在本批第一份结果之前：
// 旧实现直接 break（后面所有消息都不进重排），新实现暂存后移。
func TestRepackOrphanResultBeforeAnyResult(t *testing.T) {
	in := msgs(t, `[
{"role":"assistant","content":"","tool_calls":[
{"id":"c0","type":"function","function":{"name":"f","arguments":"{}"}}]},
{"role":"tool","tool_call_id":"ghost","content":"orphan"},
{"role":"tool","tool_call_id":"c0","content":"r0"},
{"role":"user","content":"next"}
]`)
	out, changed := repackToolResultBlocks(in)
	if !changed {
		t.Fatal("孤儿结果后移应报告 changed=true")
	}
	want := []string{"assistant", "tool:c0", "tool:ghost", "user"}
	seq := repackSeqOf(out)
	if len(seq) != len(want) {
		t.Fatalf("消息数不符：got %v want %v", seq, want)
	}
	for i := range want {
		if seq[i] != want[i] {
			t.Fatalf("[%d] = %s want %s（got %v）", i, seq[i], want[i], seq)
		}
	}
}

// TestRepackOrphanOnlyNoReorder 孤儿是唯一「结果」时顺序本就无需改动：
// changed 必须为 false（零改动返回原 slice），删除交给 cleanup。
func TestRepackOrphanOnlyNoReorder(t *testing.T) {
	in := msgs(t, `[
{"role":"assistant","content":"","tool_calls":[
{"id":"c0","type":"function","function":{"name":"f","arguments":"{}"}}]},
{"role":"tool","tool_call_id":"ghost","content":"orphan"},
{"role":"user","content":"next"}
]`)
	out, changed := repackToolResultBlocks(in)
	if changed {
		t.Fatal("仅孤儿结果时顺序不变，changed 应为 false")
	}
	if len(out) != len(in) {
		t.Fatalf("零改动不应改变长度：%d -> %d", len(in), len(out))
	}
}

// TestPrepareBodyToolPairingDedupAndOrphan 端到端（生产转换路径 PrepareBodyOpt）：
// 同批内「重复结果 + 孤儿结果」同时出现，出站载荷必须结果连续、配对对称、无重复。
func TestPrepareBodyToolPairingDedupAndOrphan(t *testing.T) {
	body := `{"model":"glm-5.2","messages":[
		{"role":"assistant","content":"","tool_calls":[
			{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}},
			{"id":"c2","type":"function","function":{"name":"f","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"r1"},
		{"role":"tool","tool_call_id":"ghost","content":"orphan"},
		{"role":"tool","tool_call_id":"c1","content":"r1-dup"},
		{"role":"tool","tool_call_id":"c2","content":"r2"},
		{"role":"user","content":"next"}
	]}`
	out := PrepareBodyOpt([]byte(body), false)
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got := obj["messages"].([]any)
	assertSummary(t, summarize(got), []string{"assistant(c1,c2)", "tool(c1)", "tool(c2)", "user(-)"})
	assertRepackPairsContiguous(t, got)
	assertPairingSymmetric(t, got)
}
