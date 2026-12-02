// reply_after_tools_retry_test.go QA-A1：11153 replyAfterTools 自愈的端到端重试测试。
//
// 权威规格（T2.2）：桥接形态是「tool 后跟至少一个 user」（tool -> user+），插入后变成
// tool -> assistant -> user*。裸 tool 结尾不属于桥接形态（不触发桥接）。
//
// 复用 handler_test.go / extra_fields_retry_test.go 的假上游与迷你池：
//   - 单账号池 + MaxRotate=1 下，tool -> user 尾巴被 11153 拒绝后同号插入空 assistant 重试成功；
//   - 尾巴不可桥接（无 tool）时只发一次、直接失败；
//   - 最多桥接一次，不死循环；
//   - 重试成功后学习，后续请求提前桥接；
//   - 重试仍失败则不学习；
//   - 已桥接（学习/强制）后再次 11153 不得触发强制重试；
//   - 与 extra_fields 回填在同一 pass 内组合；
//   - 与 payload 的 merge/cleanup 顺序一致（合并后补空格；tool 被 cleanup 删除后尾巴不可桥接）。
package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"workbuddy2api/internal/auth"
)

const rat11153Body = `{"code":"11153","message":"must end with a user message"}`

// ratBridgeableBody 构造尾部为 tool -> user 的请求体（call-only 模型）。
// 这是既触发 11153、又符合桥接形态（tool 后至少有 user）的报文。
func ratBridgeableBody(model string) string {
	return `{"model":"` + model + `","stream":true,"messages":[
		{"role":"user","content":"use tool"},
		{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"result"},
		{"role":"user","content":"continue"}
	]}`
}

// ratOutMessages 解析出站 body 的 messages。
func ratOutMessages(t *testing.T, body string) []map[string]any {
	t.Helper()
	var obj struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &obj); err != nil {
		t.Fatalf("出站 body 不是 JSON: %v body=%s", err, body)
	}
	return obj.Messages
}

// ratToolIndex 返回最后一条 role=tool 的下标（无则 -1）。
func ratToolIndex(msgs []map[string]any) int {
	idx := -1
	for i, m := range msgs {
		if r, _ := m["role"].(string); r == "tool" {
			idx = i
		}
	}
	return idx
}

// ratBridged 判断出站 body 是否已在最后一条 tool 之后插入了桥接 assistant
// （assistant 紧跟 tool，且 content 恰为空串）。
func ratBridged(body string) bool {
	var obj struct {
		Messages []map[string]any `json:"messages"`
	}
	if json.Unmarshal([]byte(body), &obj) != nil {
		return false
	}
	i := ratToolIndex(obj.Messages)
	if i < 0 || i+1 >= len(obj.Messages) {
		return false
	}
	next := obj.Messages[i+1]
	if r, _ := next["role"].(string); r != "assistant" {
		return false
	}
	c, ok := next["content"].(string)
	return ok && c == ""
}

// ratAssertBridgeAfterTool 断言 tool 之后紧跟一条空 assistant，且其后仍是原来的 user。
func ratAssertBridgeAfterTool(t *testing.T, body string) {
	t.Helper()
	msgs := ratOutMessages(t, body)
	i := ratToolIndex(msgs)
	if i < 0 {
		t.Fatalf("出站 body 无 tool 消息: %s", body)
	}
	if i+1 >= len(msgs) {
		t.Fatalf("tool 之后没有消息（未桥接）: %s", body)
	}
	next := msgs[i+1]
	if r, _ := next["role"].(string); r != "assistant" {
		t.Fatalf("tool 之后 role=%q want assistant: %s", r, body)
	}
	if c, ok := next["content"].(string); !ok || c != "" {
		t.Fatalf("桥接 assistant content=%#v want 空串: %s", next["content"], body)
	}
	if i+2 >= len(msgs) {
		t.Fatalf("桥接 assistant 之后缺少原 user 消息: %s", body)
	}
	if r, _ := msgs[i+2]["role"].(string); r != "user" {
		t.Fatalf("桥接 assistant 之后 role=%q want user: %s", r, body)
	}
}

// ---------------------------------------------------------------------------
// 1) 单账号池 / MaxRotate=1：11153 → 桥接重试成功，不罚号
// ---------------------------------------------------------------------------

func TestReplyAfterToolsRetryBridgeSuccessMaxRotateOne(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		if ratBridged(body) {
			return 200, efSimpleReply("kimi-k3.1-pro", "ok")
		}
		return 400, rat11153Body
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, ratBridgeableBody("kimi-k3.1-pro")))
	if rr.Code != 200 {
		t.Fatalf("桥接重试后应 200，实际 %d body=%s（上游调用=%d）",
			rr.Code, rr.Body.String(), len(rec.snapshot()))
	}

	calls := rec.snapshot()
	if len(calls) != 2 {
		t.Fatalf("上游调用次数=%d want 2（首次 11153 + 桥接重试）", len(calls))
	}
	if ratBridged(calls[0].body) {
		t.Fatalf("首次请求不应已桥接: %s", calls[0].body)
	}
	ratAssertBridgeAfterTool(t, calls[1].body)
	if calls[0].auth != calls[1].auth {
		t.Fatalf("桥接重试必须同号：%q -> %q", calls[0].auth, calls[1].auth)
	}

	s, ok := p.Status("u1")
	if !ok {
		t.Fatal("账号状态缺失")
	}
	if s.Disabled {
		t.Fatalf("11153 自愈不应禁用账号: %+v", s)
	}
	if s.Cooling {
		t.Fatalf("11153 自愈不应冷却账号: %+v", s)
	}
	if s.ErrTotal != 0 {
		t.Fatalf("11153 自愈不应记失败: err_total=%d", s.ErrTotal)
	}
	if s.SuccessCount < 1 {
		t.Fatalf("桥接重试成功应记 success_count>=1, got %d", s.SuccessCount)
	}
}

// ---------------------------------------------------------------------------
// 2) 尾部不可桥接（无 tool）：只发一次、不插入 assistant
// ---------------------------------------------------------------------------

func TestReplyAfterToolsNoRetryWhenTailNotTool(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		return 400, rat11153Body
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	body := `{"model":"kimi-k3.1-pro","stream":true,"messages":[
		{"role":"user","content":"hi"},
		{"role":"user","content":"again"}
	]}`
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, body))
	if rr.Code == 200 {
		t.Fatalf("不可桥接的 11153 不应被伪造成成功")
	}
	// 错误必须真实上抛（不能静默吞掉 11153 原文）。
	if !strings.Contains(rr.Body.String(), "11153") {
		t.Fatalf("响应体应带上游 11153 原文，实际 %d body=%s", rr.Code, rr.Body.String())
	}
	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("上游调用次数=%d want 1（无 tool 尾巴不重试）calls=%v", len(calls), calls)
	}
	if ratBridged(calls[0].body) {
		t.Fatalf("不可桥接请求不应插入 assistant: %s", calls[0].body)
	}
}

// ---------------------------------------------------------------------------
// 3) 最多桥接一次：上游持续 11153 时恰好 2 次调用后终止
// ---------------------------------------------------------------------------

func TestReplyAfterToolsAtMostOneRetry(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		return 400, rat11153Body
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, ratBridgeableBody("kimi-k3.1-pro")))
	if rr.Code == 200 {
		t.Fatalf("持续 11153 不应被伪造成成功")
	}
	calls := rec.snapshot()
	if len(calls) != 2 {
		t.Fatalf("上游调用次数=%d want 2（只允许一次桥接重试，不得死循环）", len(calls))
	}
	if ratBridged(calls[0].body) {
		t.Fatalf("首次请求不应已桥接: %s", calls[0].body)
	}
	ratAssertBridgeAfterTool(t, calls[1].body)
}

// ---------------------------------------------------------------------------
// 4) 重试成功后学习：后续请求首次出站即桥接
// ---------------------------------------------------------------------------

func TestReplyAfterToolsLearnsOnRetrySuccess(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		if ratBridged(body) {
			return 200, efSimpleReply("kimi-k3.1-pro", "ok")
		}
		return 400, rat11153Body
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, efPost(t, ratBridgeableBody("kimi-k3.1-pro")))
	if rr1.Code != 200 {
		t.Fatalf("第一次请求应自愈成功，实际 %d body=%s", rr1.Code, rr1.Body.String())
	}

	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, efPost(t, ratBridgeableBody("kimi-k3.1-pro")))
	if rr2.Code != 200 {
		t.Fatalf("第二次请求应 200，实际 %d body=%s", rr2.Code, rr2.Body.String())
	}

	calls := rec.snapshot()
	if len(calls) != 3 {
		t.Fatalf("上游调用次数=%d want 3（首次两发 + 学习后一发）", len(calls))
	}
	if !ratBridged(calls[2].body) {
		t.Fatalf("学习后第二次请求的首次出站应已桥接: %s", calls[2].body)
	}
}

// ---------------------------------------------------------------------------
// 5) 重试仍失败不学习：后续请求首次出站不桥接
// ---------------------------------------------------------------------------

func TestReplyAfterToolsNoLearningWhenRetryFails(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		return 400, rat11153Body
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, efPost(t, ratBridgeableBody("kimi-k3.1-pro")))
	if rr1.Code == 200 {
		t.Fatalf("持续 11153 不应成功")
	}
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, efPost(t, ratBridgeableBody("kimi-k3.1-pro")))
	if rr2.Code == 200 {
		t.Fatalf("持续 11153 不应成功")
	}

	calls := rec.snapshot()
	if len(calls) != 4 {
		t.Fatalf("上游调用次数=%d want 4（两次请求各首发+桥接重试）", len(calls))
	}
	if ratBridged(calls[2].body) {
		t.Fatalf("重试失败不应学习：第二次请求首次出站不得桥接: %s", calls[2].body)
	}
	ratAssertBridgeAfterTool(t, calls[3].body)
}

// ---------------------------------------------------------------------------
// 6) ReplyAfterToolsApplied 守卫：已提前桥接时 11153 不得再触发强制重试
// ---------------------------------------------------------------------------

func TestReplyAfterToolsAppliedGuardNoForcedRetry(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		return 400, rat11153Body
	})
	a := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	// 预置学习集，模拟"已提前桥接"（学习路径）。
	up.MarkAfterToolsModel(a, "kimi-k3.1-pro")

	p := testPoolWith(a)
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, ratBridgeableBody("kimi-k3.1-pro")))
	if rr.Code == 200 {
		t.Fatalf("持续 11153 不应成功")
	}

	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("上游调用次数=%d want 1（首发已桥接，11153 不得触发强制重试）", len(calls))
	}
	ratAssertBridgeAfterTool(t, calls[0].body)
}

// ---------------------------------------------------------------------------
// 7) 与 extra_fields 组合：11153 桥接重试仍回填缓存签名
// ---------------------------------------------------------------------------

func TestReplyAfterToolsComposesWithExtraFields(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		if idx == 0 {
			return 200, efToolCallReply("kimi-k3.1-pro", "call_1", "SIG-TC")
		}
		if ratBridged(body) {
			return 200, efSimpleReply("kimi-k3.1-pro", "ok")
		}
		return 400, rat11153Body
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	turn1 := `{"model":"kimi-k3.1-pro","stream":true,"metadata":{"conversation_id":"conv-rat7"},"messages":[
		{"role":"user","content":"use tool"}
	]}`
	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, efPost(t, turn1))
	if rr1.Code != 200 {
		t.Fatalf("turn1 状态=%d body=%s", rr1.Code, rr1.Body.String())
	}

	// tool -> user 尾巴：既触发 11153，也可桥接。
	turn2 := `{"model":"kimi-k3.1-pro","stream":true,"metadata":{"conversation_id":"conv-rat7"},"messages":[
		{"role":"user","content":"use tool"},
		{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"call_1","content":"result"},
		{"role":"user","content":"continue"}
	]}`
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, efPost(t, turn2))
	if rr2.Code != 200 {
		t.Fatalf("桥接 + 回填后应 200，实际 %d body=%s", rr2.Code, rr2.Body.String())
	}

	calls := rec.snapshot()
	if len(calls) != 3 {
		t.Fatalf("上游调用次数=%d want 3（turn1 + 11153 + 桥接重试）", len(calls))
	}
	ratAssertBridgeAfterTool(t, calls[2].body)

	// 重试出站仍带缓存的思考签名。
	var obj map[string]any
	if err := json.Unmarshal([]byte(calls[2].body), &obj); err != nil {
		t.Fatalf("重试 body 解析失败: %v", err)
	}
	msgs, _ := obj["messages"].([]any)
	var sig string
	for _, m := range msgs {
		mm, ok := m.(map[string]any)
		if !ok {
			continue
		}
		if r, _ := mm["role"].(string); r != "assistant" {
			continue
		}
		if _, has := mm["tool_calls"]; !has {
			continue
		}
		ef, ok := mm["extra_fields"].(map[string]any)
		if !ok {
			t.Fatalf("带 tool_calls 的 assistant 未回填 extra_fields: %v", mm)
		}
		sig, _ = ef["thinking_signature"].(string)
	}
	if sig != "SIG-TC" {
		t.Fatalf("重试出站 thinking_signature=%q want SIG-TC", sig)
	}
}

// ---------------------------------------------------------------------------
// 8a) payload 顺序：背靠背 assistant 合并后仍补空格
// ---------------------------------------------------------------------------

func TestReplyAfterToolsPayloadMergeOrdering(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		return 200, efSimpleReply("kimi-k3.1-pro", "ok")
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})

	// 背靠背的两条 assistant(tool_calls) → 合并成一条后补空格。
	mergedBody := `{"model":"kimi-k3.1-pro","stream":true,"messages":[
		{"role":"user","content":"u"},
		{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"assistant","content":"","tool_calls":[{"id":"c2","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"r1"},
		{"role":"tool","tool_call_id":"c2","content":"r2"},
		{"role":"user","content":"go"}
	]}`
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, mergedBody))
	if rr.Code != 200 {
		t.Fatalf("合并用例状态=%d body=%s", rr.Code, rr.Body.String())
	}
	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("上游调用次数=%d want 1", len(calls))
	}
	msgs := ratOutMessages(t, calls[0].body)
	// ensureFirstSystem 会补一条 system，合并后应为：system, user, assistant, tool, tool, user。
	if len(msgs) != 6 {
		t.Fatalf("合并后消息数=%d want 6: %s", len(msgs), calls[0].body)
	}
	ai := -1
	for i, m := range msgs {
		if r, _ := m["role"].(string); r == "assistant" {
			ai = i
			break
		}
	}
	if ai < 0 {
		t.Fatalf("出站 body 无 assistant: %s", calls[0].body)
	}
	if tcs, _ := msgs[ai]["tool_calls"].([]any); len(tcs) != 2 {
		t.Fatalf("合并后 tool_calls=%d want 2", len(tcs))
	}
	if got := msgs[ai]["content"]; got != " " {
		t.Fatalf("合并后 assistant content=%#v want \" \"", got)
	}
}

// ---------------------------------------------------------------------------
// 8b) payload 顺序：唯一的 tool 被 cleanup 删除后尾巴不可桥接，不插 assistant，
//     且 handler 依出站钩子的 CanReplyAfterToolsOut 判定，不发起注定 no-op 的重试
// ---------------------------------------------------------------------------

func TestReplyAfterToolsPayloadOrphanNotBridgeable(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		if ratBridged(body) {
			return 200, efSimpleReply("kimi-k3.1-pro", "ok")
		}
		return 400, rat11153Body
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	// 原始尾巴是 tool -> user（CanReplyAfterTools(raw) 为 true），但：
	//   - c1 声明的 tool_calls 没有配对结果 → cleanup 删除 tool_calls 键；
	//   - tool c9 没有对应调用（孤儿）→ cleanup 删除整条 tool 消息。
	// cleanup 之后已无 tool，钩子无法桥接（不得凭空插入 assistant）；handler 用的是
	// 钩子内出站口径的 CanReplyAfterToolsOut（cleanup/降级/桥接之前），此时为 false，
	// 因此不会为一个注定失败的桥接再打一次上游 —— 只发一次请求。
	body := `{"model":"kimi-k3.1-pro","stream":true,"messages":[
		{"role":"user","content":"u"},
		{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c9","content":"orphan"},
		{"role":"user","content":"go"}
	]}`
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, body))
	if rr.Code == 200 {
		t.Fatalf("tool 被清理后桥接不可能生效，11153 不应被伪造成成功")
	}

	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("上游调用次数=%d want 1（cleanup 后出站尾巴已不可桥接，不得白烧一次 11153 重试）", len(calls))
	}
	// 唯一一次出站已无 tool，且没有桥接 assistant。
	for i, c := range calls {
		msgs := ratOutMessages(t, c.body)
		if ratToolIndex(msgs) >= 0 {
			t.Fatalf("第 %d 次出站仍含 tool 消息（cleanup 未生效）: %s", i, c.body)
		}
		if ratBridged(c.body) {
			t.Fatalf("第 %d 次出站不应插入桥接 assistant: %s", i, c.body)
		}
		for _, m := range msgs {
			if r, _ := m["role"].(string); r != "assistant" {
				continue
			}
			if _, has := m["tool_calls"]; has {
				t.Fatalf("第 %d 次出站 assistant 仍带 tool_calls（孤儿未清理）: %s", i, c.body)
			}
		}
	}
}
