// call_text_test.go QA-A1：call-only 模型（kimi-k3.1-pro 系）空正文补位的单元与管线集成测试。
//
// 覆盖：
//   - isCallTextModel 的前缀剥离 / 大小写 / 空白 / 近名模型排除；
//   - isEmptyCallContent 对 nil / 空串 / text 块数组 / 非 text 块 / 非字符串的判定；
//   - normalizeCallText 只改 assistant(tool_calls) 的空正文，且幂等；
//   - 经 PrepareBodyOptWithEffortsAndExtra 的管线顺序：先 merge/cleanup，再补空格。
package upstream

import (
	"encoding/json"
	"reflect"
	"testing"
)

// ctParseObj 把 JSON 对象解析成 map（测试数据都是对象）。
func ctParseObj(t *testing.T, s string) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(s), &obj); err != nil {
		t.Fatalf("parse obj: %v body=%s", err, s)
	}
	return obj
}

// ctMessages 取 obj["messages"]。
func ctMessages(t *testing.T, obj map[string]any) []any {
	t.Helper()
	msgs, ok := obj["messages"].([]any)
	if !ok {
		t.Fatalf("messages 不是数组: %#v", obj["messages"])
	}
	return msgs
}

// ctRole 取消息 role。
func ctRole(t *testing.T, m any) string {
	t.Helper()
	mm, ok := m.(map[string]any)
	if !ok {
		t.Fatalf("消息不是对象: %#v", m)
	}
	r, _ := mm["role"].(string)
	return r
}

// ctContent 取消息 content 原值。
func ctContent(t *testing.T, m any) any {
	t.Helper()
	mm, ok := m.(map[string]any)
	if !ok {
		t.Fatalf("消息不是对象: %#v", m)
	}
	return mm["content"]
}

// ---------------------------------------------------------------------------
// 1) isCallTextModel
// ---------------------------------------------------------------------------

func TestIsCallTextModel(t *testing.T) {
	wantTrue := []string{
		"kimi-k3.1-pro",
		"kimi-k3.1-pro-0715",
		"kimi-k3.1-pro-x",
		"cn/kimi-k3.1-pro",
		"global/kimi-k3.1-pro-extra",
		"workbuddy/Kimi-K3.1-Pro",
		"  KIMI-K3.1-PRO  ",
	}
	for _, m := range wantTrue {
		if !isCallTextModel(m) {
			t.Errorf("isCallTextModel(%q) = false, want true", m)
		}
	}

	wantFalse := []string{
		"kimi-k3",
		"kimi-k3-1",
		"kimi-k2.6",
		"kimi-k3.1",
		"",
		"gpt-5",
	}
	for _, m := range wantFalse {
		if isCallTextModel(m) {
			t.Errorf("isCallTextModel(%q) = true, want false", m)
		}
	}
}

// ---------------------------------------------------------------------------
// 2) isEmptyCallContent
// ---------------------------------------------------------------------------

func TestIsEmptyCallContent(t *testing.T) {
	emptyText := map[string]any{"type": "text", "text": ""}
	cases := []struct {
		name string
		in   any
		want bool
	}{
		{"nil", nil, true},
		{"空串", "", true},
		{"空数组", []any{}, true},
		{"单个空 text 块", []any{emptyText}, true},
		{"两个空 text 块", []any{emptyText, cloneJSONValue(emptyText)}, true},
		{"空格字符串", " ", false},
		{"非空字符串", "x", false},
		{"image_url 块", []any{map[string]any{"type": "image_url"}}, false},
		{"非空 text 块", []any{map[string]any{"type": "text", "text": "x"}}, false},
		{"text 块缺 text 键", []any{map[string]any{"type": "text"}}, false},
		{"字符串数组元素", []any{"string"}, false},
		{"数字", 123, false},
		{"空对象", map[string]any{}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isEmptyCallContent(c.in); got != c.want {
				t.Fatalf("isEmptyCallContent(%#v) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 3) normalizeCallText
// ---------------------------------------------------------------------------

const ctToolCalls = `"tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}]`

func TestNormalizeCallTextAssistantEmptyContent(t *testing.T) {
	cases := []struct {
		name    string
		content string // JSON 片段
	}{
		{"空串", `""`},
		{"null", `null`},
		{"全空 text 块数组", `[{"type":"text","text":""}]`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := `{"model":"kimi-k3.1-pro","messages":[{"role":"assistant","content":` + c.content + `,` + ctToolCalls + `}]}`
			obj := ctParseObj(t, body)
			if !normalizeCallText(obj) {
				t.Fatal("normalizeCallText 返回 false，want true")
			}
			msgs := ctMessages(t, obj)
			if got := ctContent(t, msgs[0]); got != callTextSpace {
				t.Fatalf("content = %#v, want %q", got, callTextSpace)
			}
			if callTextSpace == "" {
				t.Fatal("占位符必须是单个空格（非空）")
			}
		})
	}
}

func TestNormalizeCallTextUntouched(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		wantSame any
	}{
		{
			"短非空正文",
			`{"model":"kimi-k3.1-pro","messages":[{"role":"assistant","content":"x",` + ctToolCalls + `}]}`,
			"x",
		},
		{
			"image_url 正文块（不算空）",
			`{"model":"kimi-k3.1-pro","messages":[{"role":"assistant","content":[{"type":"image_url"}],` + ctToolCalls + `}]}`,
			[]any{map[string]any{"type": "image_url"}},
		},
		{
			"user 角色",
			`{"model":"kimi-k3.1-pro","messages":[{"role":"user","content":""}]}`,
			"",
		},
		{
			"assistant 无 tool_calls",
			`{"model":"kimi-k3.1-pro","messages":[{"role":"assistant","content":""}]}`,
			"",
		},
		{
			"assistant 空 tool_calls 数组",
			`{"model":"kimi-k3.1-pro","messages":[{"role":"assistant","content":"","tool_calls":[]}]}`,
			"",
		},
		{
			"模型不匹配",
			`{"model":"kimi-k3","messages":[{"role":"assistant","content":"",` + ctToolCalls + `}]}`,
			"",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			obj := ctParseObj(t, c.body)
			if normalizeCallText(obj) {
				t.Fatalf("normalizeCallText 返回 true，want false; obj=%v", obj)
			}
			msgs := ctMessages(t, obj)
			if got := ctContent(t, msgs[0]); !reflect.DeepEqual(got, c.wantSame) {
				t.Fatalf("content = %#v，应原样保持 %#v", got, c.wantSame)
			}
		})
	}

	if normalizeCallText(nil) {
		t.Fatal("nil obj 应返回 false")
	}
}

func TestNormalizeCallTextIdempotent(t *testing.T) {
	obj := ctParseObj(t, `{"model":"kimi-k3.1-pro","messages":[{"role":"assistant","content":"",`+ctToolCalls+`}]}`)
	if !normalizeCallText(obj) {
		t.Fatal("第一次调用应返回 true")
	}
	msgs := ctMessages(t, obj)
	if got := ctContent(t, msgs[0]); got != " " {
		t.Fatalf("第一次补位 content=%#v want \" \"", got)
	}
	if normalizeCallText(obj) {
		t.Fatal("第二次调用应返回 false（幂等）")
	}
	msgs = ctMessages(t, obj)
	if got := ctContent(t, msgs[0]); got != " " {
		t.Fatalf("第二次后 content=%#v want \" \"", got)
	}
}

func TestNormalizeCallTextMultipleMessages(t *testing.T) {
	obj := ctParseObj(t, `{"model":"kimi-k3.1-pro","messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":"",`+ctToolCalls+`},
		{"role":"tool","tool_call_id":"c1","content":"r"},
		{"role":"assistant","content":"keep me",`+ctToolCalls+`},
		{"role":"assistant","content":"",`+ctToolCalls+`}
	]}`)
	if !normalizeCallText(obj) {
		t.Fatal("应至少改动一条消息")
	}
	msgs := ctMessages(t, obj)
	if got := ctContent(t, msgs[0]); got != "hi" {
		t.Fatalf("user content=%#v want hi", got)
	}
	if got := ctContent(t, msgs[1]); got != " " {
		t.Fatalf("第一条 assistant content=%#v want \" \"", got)
	}
	if got := ctContent(t, msgs[3]); got != "keep me" {
		t.Fatalf("非空 assistant content=%#v want keep me", got)
	}
	if got := ctContent(t, msgs[4]); got != " " {
		t.Fatalf("最后一条 assistant content=%#v want \" \"", got)
	}
}

// ---------------------------------------------------------------------------
// 4) 管线集成：PrepareBodyOptWithEffortsAndExtra（先 merge/repack/cleanup 再补空格）
// ---------------------------------------------------------------------------

func TestPrepareBodyCallTextAfterMerge(t *testing.T) {
	// 两条背靠背 assistant(tool_calls, content="")，都有配对结果 → 先合并成一条，再补空格。
	body := `{"model":"kimi-k3.1-pro","messages":[
		{"role":"user","content":"u"},
		{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"assistant","content":"","tool_calls":[{"id":"c2","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"r1"},
		{"role":"tool","tool_call_id":"c2","content":"r2"},
		{"role":"user","content":"go"}
	]}`
	out := PrepareBodyOptWithEffortsAndExtra([]byte(body), false, nil, nil)
	obj := ctParseObj(t, string(out))
	msgs := ctMessages(t, obj)

	// 合并后消息数：user, assistant(merged), tool, tool, user
	if len(msgs) != 5 {
		t.Fatalf("messages 数=%d want 5（背靠背 assistant 应合并）msgs=%v", len(msgs), msgs)
	}
	if ctRole(t, msgs[1]) != "assistant" {
		t.Fatalf("第 2 条 role=%q want assistant", ctRole(t, msgs[1]))
	}
	mm := msgs[1].(map[string]any)
	tcs, _ := mm["tool_calls"].([]any)
	if len(tcs) != 2 {
		t.Fatalf("合并后 tool_calls=%d want 2", len(tcs))
	}
	if got := mm["content"]; got != " " {
		t.Fatalf("合并后的 assistant content=%#v want \" \"", got)
	}
}

func TestPrepareBodyCallTextOrphanToolCallsRemoved(t *testing.T) {
	// c2 没有配对结果 → cleanupOrphanToolCalls 删掉该 assistant 的 tool_calls 键；
	// 孤儿 tool 消息（c9）被删除。最终只有 c1 的 assistant 被补空格，且不 panic。
	body := `{"model":"kimi-k3.1-pro","messages":[
		{"role":"user","content":"u"},
		{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"user","content":"mid"},
		{"role":"assistant","content":"","tool_calls":[{"id":"c2","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"r1"},
		{"role":"tool","tool_call_id":"c9","content":"orphan"}
	]}`
	out := PrepareBodyOptWithEffortsAndExtra([]byte(body), false, nil, nil)
	obj := ctParseObj(t, string(out))
	msgs := ctMessages(t, obj)

	var assistants []map[string]any
	for _, m := range msgs {
		mm, ok := m.(map[string]any)
		if !ok {
			continue
		}
		if r, _ := mm["role"].(string); r == "assistant" {
			assistants = append(assistants, mm)
		}
	}
	if len(assistants) != 2 {
		t.Fatalf("assistant 条数=%d want 2: %v", len(assistants), msgs)
	}
	if got := assistants[0]["content"]; got != " " {
		t.Fatalf("保留下来的 assistant(c1) content=%#v want \" \"", got)
	}
	if _, has := assistants[1]["tool_calls"]; has {
		t.Fatalf("孤儿 tool_calls 未被清理: %v", assistants[1])
	}
	if got := assistants[1]["content"]; got != "" {
		t.Fatalf("无 tool_calls 的 assistant 不应补位，content=%#v", got)
	}
}

func TestPrepareBodyCallTextNonCallModelUntouched(t *testing.T) {
	body := `{"model":"kimi-k3","messages":[
		{"role":"user","content":"u"},
		{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"r1"},
		{"role":"user","content":"go"}
	]}`
	out := PrepareBodyOptWithEffortsAndExtra([]byte(body), false, nil, nil)
	obj := ctParseObj(t, string(out))
	msgs := ctMessages(t, obj)
	if got := ctContent(t, msgs[1]); got != "" {
		t.Fatalf("非 call-only 模型 content=%#v want 空（零改动）", got)
	}
}
