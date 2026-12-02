package upstream

import (
	"encoding/json"
	"testing"
)

// 本文件独立覆盖 P0-1：小输出预算（max_tokens ∈ (0,1024]）跳过默认思考注入。
//
// 契约（见 thinking.go 的 smallThinkingBudget / isSmallOutputBudget / hasExplicitEffort）：
//   - 无显式 thinking.type 且无显式 effort（reasoning_effort / reasoningEffort /
//     reasoning.effort）时，小预算跳过 thinking.type=enabled 与默认 reasoning_effort 注入；
//   - max_tokens 缺失 / 0 / -1 / 非数值 / >1024 一律保持原注入行为；
//   - 客户端显式 thinking.type 或 effort 时严格尊重，小预算不改变显式意图；
//   - 小预算 + 单轮无痕迹 → backfillReasoningContent 不补 reasoning 占位；
//     多轮带历史痕迹 → 照常回填（hasTrace 半边不受预算影响）。

// qaTopField 取输出 body 的顶层字段（存在性 + 值）。
func qaTopField(t *testing.T, out []byte, key string) (any, bool) {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("unmarshal out: %v (out=%s)", err, out)
	}
	v, ok := m[key]
	return v, ok
}

// qaPrepare 以原始 JSON body 走完整出站改写管线。
func qaPrepare(t *testing.T, body string, sanitize bool) []byte {
	t.Helper()
	return PrepareBodyOptWithEfforts([]byte(body), sanitize, nil)
}

// TestSmallOutputBudgetUnit 直接单测 isSmallOutputBudget 的类型/边界口径：
// 仅 max_tokens 的 float64/int64/int 三型参与判定，(0,1024] 为真，其余全部 false。
func TestSmallOutputBudgetUnit(t *testing.T) {
	cases := []struct {
		name string
		obj  map[string]any
		want bool
	}{
		{"float64 1024 边界内", map[string]any{"max_tokens": float64(1024)}, true},
		{"float64 1 最小正数", map[string]any{"max_tokens": float64(1)}, true},
		{"float64 1024.5 越界", map[string]any{"max_tokens": float64(1024.5)}, false},
		{"float64 1025 越界", map[string]any{"max_tokens": float64(1025)}, false},
		{"float64 0 不算小预算", map[string]any{"max_tokens": float64(0)}, false},
		{"float64 -1（不限语义）", map[string]any{"max_tokens": float64(-1)}, false},
		{"int 512", map[string]any{"max_tokens": int(512)}, true},
		{"int64 1024", map[string]any{"max_tokens": int64(1024)}, true},
		{"int64 1025", map[string]any{"max_tokens": int64(1025)}, false},
		{"字符串非数值", map[string]any{"max_tokens": "1024"}, false},
		{"null", map[string]any{"max_tokens": nil}, false},
		{"bool", map[string]any{"max_tokens": true}, false},
		{"缺失", map[string]any{}, false},
		{"只看 max_tokens 不看 max_completion_tokens", map[string]any{"max_completion_tokens": float64(256)}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isSmallOutputBudget(c.obj); got != c.want {
				t.Fatalf("isSmallOutputBudget(%v) = %v want %v", c.obj, got, c.want)
			}
		})
	}
}

// TestSmallBudgetSkipsDefaultInjection 小预算跳过默认注入；阈值外/缺失/非法值保持注入。
func TestSmallBudgetSkipsDefaultInjection(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantTyp string // "" 表示 thinking 字段应缺失
		wantEff string // "" 表示 reasoning_effort 应缺失
	}{
		{
			name:    "1024 边界值跳过",
			body:    `{"model":"deepseek-v4-flash","max_tokens":1024,"messages":[]}`,
			wantTyp: "", wantEff: "",
		},
		{
			name:    "512 跳过",
			body:    `{"model":"deepseek-v4-flash","max_tokens":512,"messages":[]}`,
			wantTyp: "", wantEff: "",
		},
		{
			name:    "1 极小预算跳过",
			body:    `{"model":"deepseek-v4-flash","max_tokens":1,"messages":[]}`,
			wantTyp: "", wantEff: "",
		},
		{
			name:    "1024.0 浮点形态跳过",
			body:    `{"model":"deepseek-v4-flash","max_tokens":1024.0,"messages":[]}`,
			wantTyp: "", wantEff: "",
		},
		{
			name:    "1024.5 越界仍注入",
			body:    `{"model":"deepseek-v4-flash","max_tokens":1024.5,"messages":[]}`,
			wantTyp: "enabled", wantEff: "max",
		},
		{
			name:    "1025 越界仍注入",
			body:    `{"model":"deepseek-v4-flash","max_tokens":1025,"messages":[]}`,
			wantTyp: "enabled", wantEff: "max",
		},
		{
			name:    "大预算仍注入",
			body:    `{"model":"deepseek-v4-flash","max_tokens":4096,"messages":[]}`,
			wantTyp: "enabled", wantEff: "max",
		},
		{
			name:    "max_tokens=0 仍注入",
			body:    `{"model":"deepseek-v4-flash","max_tokens":0,"messages":[]}`,
			wantTyp: "enabled", wantEff: "max",
		},
		{
			name:    "max_tokens=-1 仍注入",
			body:    `{"model":"deepseek-v4-flash","max_tokens":-1,"messages":[]}`,
			wantTyp: "enabled", wantEff: "max",
		},
		{
			name:    "max_tokens 非数值仍注入",
			body:    `{"model":"deepseek-v4-flash","max_tokens":"1024","messages":[]}`,
			wantTyp: "enabled", wantEff: "max",
		},
		{
			name:    "max_tokens=null 仍注入",
			body:    `{"model":"deepseek-v4-flash","max_tokens":null,"messages":[]}`,
			wantTyp: "enabled", wantEff: "max",
		},
		{
			name:    "max_tokens 缺失仍注入",
			body:    `{"model":"deepseek-v4-flash","messages":[]}`,
			wantTyp: "enabled", wantEff: "max",
		},
		{
			name:    "max_completion_tokens=500 映射后跳过",
			body:    `{"model":"deepseek-v4-flash","max_completion_tokens":500,"messages":[]}`,
			wantTyp: "", wantEff: "",
		},
		{
			name:    "max_completion_tokens=4096 映射后注入",
			body:    `{"model":"deepseek-v4-flash","max_completion_tokens":4096,"messages":[]}`,
			wantTyp: "enabled", wantEff: "max",
		},
		{
			name:    "两字段并存时以 max_completion_tokens 覆盖后判定（2048 注入）",
			body:    `{"model":"deepseek-v4-flash","max_tokens":512,"max_completion_tokens":2048,"messages":[]}`,
			wantTyp: "enabled", wantEff: "max",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := qaPrepare(t, c.body, false)
			typ, hasThinking := getThinkingType(t, out)
			if c.wantTyp == "" {
				if hasThinking {
					t.Fatalf("thinking 应缺失，got type=%q (out=%s)", typ, out)
				}
			} else {
				if !hasThinking || typ != c.wantTyp {
					t.Fatalf("thinking.type=%q present=%v want %q (out=%s)", typ, hasThinking, c.wantTyp, out)
				}
			}
			eff, hasEff := objFieldString(t, out, "reasoning_effort")
			if c.wantEff == "" {
				if hasEff {
					t.Fatalf("reasoning_effort 应缺失，got %q (out=%s)", eff, out)
				}
			} else if !hasEff || eff != c.wantEff {
				t.Fatalf("reasoning_effort=%q present=%v want %q (out=%s)", eff, hasEff, c.wantEff, out)
			}
			// max_completion_tokens 无论预算都必须被映射删除（既有契约）。
			if _, hasMCT := qaTopField(t, out, "max_completion_tokens"); hasMCT {
				t.Fatalf("max_completion_tokens 应映射删除 (out=%s)", out)
			}
		})
	}
}

// TestSmallBudgetRespectsExplicitIntent 小预算下客户端显式 thinking.type / effort
// 一律尊重：不因预算小就吞掉显式开关。
func TestSmallBudgetRespectsExplicitIntent(t *testing.T) {
	t.Run("显式 enabled 保留并补默认档", func(t *testing.T) {
		out := qaPrepare(t, `{"model":"deepseek-v4-flash","max_tokens":512,"thinking":{"type":"enabled"},"messages":[]}`, false)
		typ, ok := getThinkingType(t, out)
		if !ok || typ != "enabled" {
			t.Fatalf("thinking.type=%q present=%v want enabled (out=%s)", typ, ok, out)
		}
		if eff, _ := objFieldString(t, out, "reasoning_effort"); eff != "max" {
			t.Fatalf("显式 enabled 缺档应补 max, got %q (out=%s)", eff, out)
		}
	})

	t.Run("显式 disabled 删除 effort 且不补默认档", func(t *testing.T) {
		out := qaPrepare(t, `{"model":"deepseek-v4-flash","max_tokens":512,"thinking":{"type":"disabled"},"reasoning_effort":"high","messages":[]}`, false)
		typ, ok := getThinkingType(t, out)
		if !ok || typ != "disabled" {
			t.Fatalf("thinking.type=%q present=%v want disabled (out=%s)", typ, ok, out)
		}
		for _, k := range []string{"reasoning_effort", "reasoningEffort"} {
			if _, has := objFieldString(t, out, k); has {
				t.Fatalf("%s 应被删除 (out=%s)", k, out)
			}
		}
	})

	t.Run("显式 enabled + 显式低档位不被覆盖", func(t *testing.T) {
		out := qaPrepare(t, `{"model":"deepseek-v4-flash","max_tokens":512,"thinking":{"type":"enabled"},"reasoning_effort":"low","messages":[]}`, false)
		typ, _ := getThinkingType(t, out)
		if typ != "enabled" {
			t.Fatalf("thinking.type=%q want enabled (out=%s)", typ, out)
		}
		if eff, _ := objFieldString(t, out, "reasoning_effort"); eff != "low" {
			t.Fatalf("显式 effort 被覆盖为 %q want low (out=%s)", eff, out)
		}
	})

	t.Run("仅有 reason_effort 时注入 thinking 但不覆盖档位", func(t *testing.T) {
		out := qaPrepare(t, `{"model":"deepseek-v4-flash","max_tokens":512,"reasoning_effort":"low","messages":[]}`, false)
		typ, ok := getThinkingType(t, out)
		if !ok || typ != "enabled" {
			t.Fatalf("thinking.type=%q present=%v want enabled (out=%s)", typ, ok, out)
		}
		if eff, _ := objFieldString(t, out, "reasoning_effort"); eff != "low" {
			t.Fatalf("reasoning_effort=%q want low (out=%s)", eff, out)
		}
	})

	t.Run("camel reasoningEffort 时注入 thinking 且不新增 snake 默认档", func(t *testing.T) {
		out := qaPrepare(t, `{"model":"deepseek-v4-flash","max_tokens":512,"reasoningEffort":"high","messages":[]}`, false)
		typ, ok := getThinkingType(t, out)
		if !ok || typ != "enabled" {
			t.Fatalf("thinking.type=%q present=%v want enabled (out=%s)", typ, ok, out)
		}
		if v, has := qaTopField(t, out, "reasoningEffort"); !has || v != "high" {
			t.Fatalf("reasoningEffort 应保留 high, got %v (out=%s)", v, out)
		}
		if _, has := objFieldString(t, out, "reasoning_effort"); has {
			t.Fatalf("已有 camel 档位不应新增 snake 默认档 (out=%s)", out)
		}
	})

	t.Run("reasoning.effort 视为显式意图（不跳过注入）", func(t *testing.T) {
		out := qaPrepare(t, `{"model":"deepseek-v4-flash","max_tokens":512,"reasoning":{"effort":"low"},"messages":[]}`, false)
		typ, ok := getThinkingType(t, out)
		if !ok || typ != "enabled" {
			t.Fatalf("thinking.type=%q present=%v want enabled（reasoning.effort 是显式意图）(out=%s)", typ, ok, out)
		}
		reasoning, has := qaTopField(t, out, "reasoning")
		if !has {
			t.Fatalf("reasoning 对象不应丢失 (out=%s)", out)
		}
		rm, _ := reasoning.(map[string]any)
		if rm["effort"] != "low" {
			t.Fatalf("reasoning.effort 应保留 low, got %v (out=%s)", rm["effort"], out)
		}
	})
}

// TestSmallBudgetNonDeepSeekReasoningModel 非 deepseek 推理模型（glm-5.3）：
// 小预算同样跳过通用默认档注入；大预算仍补默认档（既有行为）。
func TestSmallBudgetNonDeepSeekReasoningModel(t *testing.T) {
	out := qaPrepare(t, `{"model":"glm-5.3","max_tokens":512,"messages":[]}`, false)
	if _, has := qaTopField(t, out, "thinking"); has {
		t.Fatalf("非 deepseek 不应注入 thinking (out=%s)", out)
	}
	if _, has := objFieldString(t, out, "reasoning_effort"); has {
		t.Fatalf("小预算不应注入默认 effort (out=%s)", out)
	}

	out = qaPrepare(t, `{"model":"glm-5.3","max_tokens":4096,"messages":[]}`, false)
	if _, has := qaTopField(t, out, "thinking"); has {
		t.Fatalf("非 deepseek 不应注入 thinking (out=%s)", out)
	}
	if eff, _ := objFieldString(t, out, "reasoning_effort"); eff != "max" {
		t.Fatalf("大预算推理模型应补默认档 max, got %q (out=%s)", eff, out)
	}
}

// TestSmallBudgetBackfillGating 小预算下的 reasoning 回填门控：
// 单轮零痕迹不补占位；多轮带痕迹照常回填。
func TestSmallBudgetBackfillGating(t *testing.T) {
	t.Run("单轮零痕迹不补 reasoning/reasoning_content", func(t *testing.T) {
		out := qaPrepare(t, `{"model":"deepseek-v4-flash","max_tokens":512,"messages":[
			{"role":"user","content":"u"},{"role":"assistant","content":"a"}]}`, false)
		if got := assistantRC(t, out); len(got) != 1 || got[0] != "<absent>" {
			t.Fatalf("零痕迹小预算不应补 reasoning_content: %v (out=%s)", got, out)
		}
		if got := assistantReasoningField(t, out); len(got) != 1 || got[0] != "<absent>" {
			t.Fatalf("零痕迹小预算不应补 reasoning: %v (out=%s)", got, out)
		}
	})

	t.Run("多轮带 reasoning 痕迹照常回填", func(t *testing.T) {
		out := qaPrepare(t, `{"model":"deepseek-v4-flash","max_tokens":512,"messages":[
			{"role":"user","content":"u1"},
			{"role":"assistant","content":"a1","reasoning":"thought-1"},
			{"role":"user","content":"u2"},
			{"role":"assistant","content":"a2"}]}`, false)
		rc := assistantRC(t, out)
		if len(rc) != 2 {
			t.Fatalf("assistant 数 = %d want 2 (out=%s)", len(rc), out)
		}
		if rc[0] != "thought-1" {
			t.Fatalf("assistant[0].reasoning_content=%q want thought-1 (out=%s)", rc[0], out)
		}
		if rc[1] == "<absent>" {
			t.Fatalf("有痕迹会话中 assistant[1].reasoning_content 应被回填 (out=%s)", out)
		}
		reasoning := assistantReasoningField(t, out)
		if len(reasoning) != 2 || reasoning[0] != "thought-1" || reasoning[1] == "<absent>" || reasoning[1] == "" {
			t.Fatalf("reasoning 镜像异常: %v (out=%s)", reasoning, out)
		}
	})

	t.Run("多轮带 reasoning_content 历史照常回填", func(t *testing.T) {
		out := qaPrepare(t, `{"model":"deepseek-v4-flash","max_tokens":512,"messages":[
			{"role":"assistant","content":"a1","reasoning_content":"rc-1"}]}`, false)
		rc := assistantRC(t, out)
		if len(rc) != 1 || rc[0] != "rc-1" {
			t.Fatalf("reasoning_content 应原样保留: %v (out=%s)", rc, out)
		}
		if r := assistantReasoningField(t, out); len(r) != 1 || r[0] != "rc-1" {
			t.Fatalf("reasoning 应镜像 rc-1: %v (out=%s)", r, out)
		}
	})

	t.Run("大预算零痕迹仍补占位（对照）", func(t *testing.T) {
		out := qaPrepare(t, `{"model":"deepseek-v4-flash","max_tokens":4096,"messages":[
			{"role":"assistant","content":"a"}]}`, false)
		rc := assistantRC(t, out)
		if len(rc) != 1 || rc[0] != "" {
			t.Fatalf("大预算零痕迹应补空串 reasoning_content: %v (out=%s)", rc, out)
		}
	})
}

// TestSmallBudgetSanitizeIndependent sanitize 开关不影响小预算判定，且 messages
// 正文不被思考注入/跳过逻辑改写。
func TestSmallBudgetSanitizeIndependent(t *testing.T) {
	body := `{"model":"deepseek-v4-flash","max_tokens":512,"messages":[
		{"role":"user","content":"keep C:\\_dir and \\0 bytes"}]}`
	for _, sanitize := range []bool{false, true} {
		out := qaPrepare(t, body, sanitize)
		if _, has := qaTopField(t, out, "thinking"); has {
			t.Fatalf("sanitize=%v 小预算不应注入 thinking (out=%s)", sanitize, out)
		}
		if _, has := objFieldString(t, out, "reasoning_effort"); has {
			t.Fatalf("sanitize=%v 小预算不应注入 effort (out=%s)", sanitize, out)
		}
		var m map[string]any
		if err := json.Unmarshal(out, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		msgs := m["messages"].([]any)
		msg := msgs[0].(map[string]any)
		if sanitize {
			// sanitize 只处理指纹文本；此处内容不含指纹，必须原样。
			if msg["content"] != `keep C:\_dir and \0 bytes` {
				t.Fatalf("sanitize=true 内容被改动: %q", msg["content"])
			}
		} else if msg["content"] != `keep C:\_dir and \0 bytes` {
			t.Fatalf("sanitize=false 内容被改动: %q", msg["content"])
		}
	}
}

// TestHasExplicitEffortUnit_QA_A2 P3-2 回归：只有 TrimSpace 后非空的 string 才算
// 客户端显式档位；空串/纯空白/null/非字符串占位一律视为“未指定”。
func TestHasExplicitEffortUnit_QA_A2(t *testing.T) {
	cases := []struct {
		name string
		obj  map[string]any
		want bool
	}{
		{"snake 有效", map[string]any{"reasoning_effort": "low"}, true},
		{"snake 首尾空白有效", map[string]any{"reasoning_effort": "  high "}, true},
		{"snake 空串", map[string]any{"reasoning_effort": ""}, false},
		{"snake 纯空白", map[string]any{"reasoning_effort": "   "}, false},
		{"snake null", map[string]any{"reasoning_effort": nil}, false},
		{"snake 数字", map[string]any{"reasoning_effort": 3}, false},
		{"camel 有效", map[string]any{"reasoningEffort": "high"}, true},
		{"camel 空串", map[string]any{"reasoningEffort": ""}, false},
		{"reasoning.effort 有效", map[string]any{"reasoning": map[string]any{"effort": "low"}}, true},
		{"reasoning.effort 空串", map[string]any{"reasoning": map[string]any{"effort": ""}}, false},
		{"reasoning.effort null", map[string]any{"reasoning": map[string]any{"effort": nil}}, false},
		{"全缺失", map[string]any{}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := hasExplicitEffort(c.obj); got != c.want {
				t.Fatalf("hasExplicitEffort(%v) = %v want %v", c.obj, got, c.want)
			}
		})
	}
}

// TestSmallBudgetPlaceholderEffortSkipped_QA_A2 P3-2 回归：小预算 + 占位 effort
// （空串/空白/null/非字符串）不得触发默认思考注入，也不得补默认档 max。
func TestSmallBudgetPlaceholderEffortSkipped_QA_A2(t *testing.T) {
	cases := []struct{ name, body string }{
		{"snake 空串", `{"model":"deepseek-v4-flash","max_tokens":512,"reasoning_effort":"","messages":[]}`},
		{"snake 纯空白", `{"model":"deepseek-v4-flash","max_tokens":512,"reasoning_effort":"   ","messages":[]}`},
		{"snake null", `{"model":"deepseek-v4-flash","max_tokens":512,"reasoning_effort":null,"messages":[]}`},
		{"snake 数字", `{"model":"deepseek-v4-flash","max_tokens":512,"reasoning_effort":3,"messages":[]}`},
		{"camel 空串", `{"model":"deepseek-v4-flash","max_tokens":512,"reasoningEffort":"","messages":[]}`},
		{"reasoning.effort 空串", `{"model":"deepseek-v4-flash","max_tokens":512,"reasoning":{"effort":""},"messages":[]}`},
		{"reasoning.effort null", `{"model":"deepseek-v4-flash","max_tokens":512,"reasoning":{"effort":null},"messages":[]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := qaPrepare(t, c.body, false)
			if typ, present := getThinkingType(t, out); present {
				t.Fatalf("占位 effort 不应触发 thinking 注入, got type=%q (out=%s)", typ, out)
			}
			for _, k := range []string{"reasoning_effort", "reasoningEffort"} {
				if eff, has := objFieldString(t, out, k); has && eff == string(defaultDeepSeekEffort) {
					t.Fatalf("占位 effort 不应补默认档 %s=%q (out=%s)", k, eff, out)
				}
			}
		})
	}
}

// TestEnsureDeepSeekEffortPlaceholderCleaned_QA_A2 P3-2 回归：需要补默认档时，
// 空串/空白/null/非字符串占位必须被清掉并替换为默认档，不得与有效档位/默认档并存。
func TestEnsureDeepSeekEffortPlaceholderCleaned_QA_A2(t *testing.T) {
	cases := []struct{ name, body string }{
		{"snake 空串", `{"model":"deepseek-v4-flash","max_tokens":4096,"reasoning_effort":"","messages":[]}`},
		{"snake 纯空白", `{"model":"deepseek-v4-flash","max_tokens":4096,"reasoning_effort":"   ","messages":[]}`},
		{"snake null", `{"model":"deepseek-v4-flash","max_tokens":4096,"reasoning_effort":null,"messages":[]}`},
		{"snake 数字", `{"model":"deepseek-v4-flash","max_tokens":4096,"reasoning_effort":3,"messages":[]}`},
		{"reasoning.effort 空串", `{"model":"deepseek-v4-flash","max_tokens":4096,"reasoning":{"effort":""},"messages":[]}`},
		{"显式 enabled + 空串", `{"model":"deepseek-v4-flash","max_tokens":4096,"thinking":{"type":"enabled"},"reasoning_effort":"","messages":[]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := qaPrepare(t, c.body, false)
			typ, present := getThinkingType(t, out)
			if !present || typ != "enabled" {
				t.Fatalf("thinking.type=%q present=%v want enabled (out=%s)", typ, present, out)
			}
			if eff, has := objFieldString(t, out, "reasoning_effort"); !has || eff != string(defaultDeepSeekEffort) {
				t.Fatalf("占位应被替换为默认档 %q, got %q present=%v (out=%s)", defaultDeepSeekEffort, eff, has, out)
			}
		})
	}

	t.Run("有效档位不被覆盖", func(t *testing.T) {
		out := qaPrepare(t, `{"model":"deepseek-v4-flash","max_tokens":4096,"reasoning_effort":"low","messages":[]}`, false)
		if eff, _ := objFieldString(t, out, "reasoning_effort"); eff != "low" {
			t.Fatalf("显式 low 被覆盖为 %q (out=%s)", eff, out)
		}
	})

	t.Run("有效 camel 档位保留且不新增 snake", func(t *testing.T) {
		out := qaPrepare(t, `{"model":"deepseek-v4-flash","max_tokens":4096,"reasoningEffort":"high","messages":[]}`, false)
		if eff, has := objFieldString(t, out, "reasoningEffort"); !has || eff != "high" {
			t.Fatalf("camel high 被改写为 %q present=%v (out=%s)", eff, has, out)
		}
		if _, has := objFieldString(t, out, "reasoning_effort"); has {
			t.Fatalf("已有有效 camel 档位不应新增 snake 默认档 (out=%s)", out)
		}
	})
}

// ---------------------------------------------------------------------------
// QA-A3 复测（F2 双字段占位清理；F3 reasoning.effort 提升）
// ---------------------------------------------------------------------------

// qaWantTopString 断言顶层字段期望值：want == "" 表示字段必须缺失，否则必须等值存在。
func qaWantTopString(t *testing.T, out []byte, key, want string) {
	t.Helper()
	got, has := objFieldString(t, out, key)
	if want == "" {
		if has {
			t.Fatalf("%s 应缺失，got %q (out=%s)", key, got, out)
		}
		return
	}
	if !has || got != want {
		t.Fatalf("%s=%q present=%v want %q (out=%s)", key, got, has, want, out)
	}
}

// TestEnsureDeepSeekEffortDualFieldCleanup_QA_A3 F2 回归：一有效一占位时占位字段
// 必须被删除（空串/纯空白/null/非字符串），不得与有效档位双字段出站；双向对称。
func TestEnsureDeepSeekEffortDualFieldCleanup_QA_A3(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantSnake string // "" 表示 reasoning_effort 必须缺失
		wantCamel string // "" 表示 reasoningEffort 必须缺失
	}{
		{
			name:      "空 snake + 有效 camel → 删 snake",
			body:      `{"model":"deepseek-v4-flash","max_tokens":4096,"reasoning_effort":"","reasoningEffort":"high","messages":[]}`,
			wantSnake: "", wantCamel: "high",
		},
		{
			name:      "null snake + 有效 camel → 删 snake",
			body:      `{"model":"deepseek-v4-flash","max_tokens":4096,"reasoning_effort":null,"reasoningEffort":"high","messages":[]}`,
			wantSnake: "", wantCamel: "high",
		},
		{
			name:      "数字 snake + 有效 camel → 删 snake",
			body:      `{"model":"deepseek-v4-flash","max_tokens":4096,"reasoning_effort":3,"reasoningEffort":"high","messages":[]}`,
			wantSnake: "", wantCamel: "high",
		},
		{
			name:      "有效 snake + 空 camel → 删 camel",
			body:      `{"model":"deepseek-v4-flash","max_tokens":4096,"reasoning_effort":"low","reasoningEffort":"","messages":[]}`,
			wantSnake: "low", wantCamel: "",
		},
		{
			name:      "有效 snake + null camel → 删 camel",
			body:      `{"model":"deepseek-v4-flash","max_tokens":4096,"reasoning_effort":"low","reasoningEffort":null,"messages":[]}`,
			wantSnake: "low", wantCamel: "",
		},
		{
			name:      "有效 snake + 数字 camel → 删 camel",
			body:      `{"model":"deepseek-v4-flash","max_tokens":4096,"reasoning_effort":"low","reasoningEffort":7,"messages":[]}`,
			wantSnake: "low", wantCamel: "",
		},
		{
			name:      "双占位 → 清空后补默认档",
			body:      `{"model":"deepseek-v4-flash","max_tokens":4096,"reasoning_effort":"  ","reasoningEffort":null,"messages":[]}`,
			wantSnake: string(defaultDeepSeekEffort), wantCamel: "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := qaPrepare(t, c.body, false)
			qaWantTopString(t, out, "reasoning_effort", c.wantSnake)
			qaWantTopString(t, out, "reasoningEffort", c.wantCamel)
			if typ, ok := getThinkingType(t, out); !ok || typ != "enabled" {
				t.Fatalf("thinking.type=%q present=%v want enabled (out=%s)", typ, ok, out)
			}
		})
	}
}

// TestReasoningDotEffortPromoted_QA_A3 F3 回归：reasoning.effort 是客户端显式档位，
// 必须提升/复制到顶层 reasoning_effort，不得被默认 max 覆盖，并继续走
// normalizeReasoningEffort 降级管线。
func TestReasoningDotEffortPromoted_QA_A3(t *testing.T) {
	body := `{"model":"deepseek-v4-flash","max_tokens":4096,"reasoning":{"effort":"low"},"messages":[]}`

	t.Run("大预算提升为顶层且不补 max", func(t *testing.T) {
		out := qaPrepare(t, body, false)
		qaWantTopString(t, out, "reasoning_effort", "low")
		qaWantTopString(t, out, "reasoningEffort", "")
		if typ, ok := getThinkingType(t, out); !ok || typ != "enabled" {
			t.Fatalf("thinking.type=%q present=%v want enabled (out=%s)", typ, ok, out)
		}
		rm, ok := qaTopField(t, out, "reasoning")
		obj, _ := rm.(map[string]any)
		if !ok || obj["effort"] != "low" {
			t.Fatalf("reasoning.effort 应保留 low, got %v (out=%s)", rm, out)
		}
	})

	t.Run("小预算显式档位不被 max 覆盖", func(t *testing.T) {
		out := qaPrepare(t, `{"model":"deepseek-v4-flash","max_tokens":512,"reasoning":{"effort":"low"},"messages":[]}`, false)
		qaWantTopString(t, out, "reasoning_effort", "low")
		if typ, ok := getThinkingType(t, out); !ok || typ != "enabled" {
			t.Fatalf("thinking.type=%q present=%v want enabled (out=%s)", typ, ok, out)
		}
	})

	t.Run("提升后走 normalizeReasoningEffort 降级", func(t *testing.T) {
		out := PrepareBodyOptWithEfforts([]byte(body), false, map[string][]string{
			"deepseek-v4-flash": {"high", "max"},
		})
		// low(2) 低于全部支持档 → 落到最低支持档 high(4)。
		qaWantTopString(t, out, "reasoning_effort", "high")
		qaWantTopString(t, out, "reasoningEffort", "")
	})

	t.Run("顶层有效档位优先于 reasoning.effort", func(t *testing.T) {
		out := qaPrepare(t, `{"model":"deepseek-v4-flash","max_tokens":4096,"reasoning_effort":"medium","reasoning":{"effort":"low"},"messages":[]}`, false)
		qaWantTopString(t, out, "reasoning_effort", "medium")
		qaWantTopString(t, out, "reasoningEffort", "")
	})

	t.Run("disabled 不提升 reasoning.effort", func(t *testing.T) {
		out := qaPrepare(t, `{"model":"deepseek-v4-flash","max_tokens":4096,"thinking":{"type":"disabled"},"reasoning":{"effort":"low"},"messages":[]}`, false)
		qaWantTopString(t, out, "reasoning_effort", "")
		qaWantTopString(t, out, "reasoningEffort", "")
		if typ, ok := getThinkingType(t, out); !ok || typ != "disabled" {
			t.Fatalf("thinking.type=%q present=%v want disabled (out=%s)", typ, ok, out)
		}
	})

	t.Run("reasoning.effort 为空串视为未指定 → 补默认档", func(t *testing.T) {
		out := qaPrepare(t, `{"model":"deepseek-v4-flash","max_tokens":4096,"reasoning":{"effort":""},"messages":[]}`, false)
		qaWantTopString(t, out, "reasoning_effort", string(defaultDeepSeekEffort))
		qaWantTopString(t, out, "reasoningEffort", "")
	})
}
