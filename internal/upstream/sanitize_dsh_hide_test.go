package upstream

// P1-3 独立 QA：hideDSHInObj / replaceDSHLines / replaceDSHProse 的角色边界、
// 路径安全与前缀安全。测试全部为纯函数断言，无网络、无时钟依赖。

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// 行级规则
// ---------------------------------------------------------------------------

func TestReplaceDSHLinesIdentitySentence(t *testing.T) {
	// 规则 1 的四种变体：逗号 / 结尾句号均可选（品牌源串）。
	brand := "You are an AI agent" + " powered by " + "DeepSeek Harness"
	cases := []struct{ name, in, want string }{
		{
			"品牌身份句（逗号+句号）",
			"You are an AI agent, powered by DeepSeek Harness.",
			"You are an AI agent.",
		},
		{
			"品牌身份句（逗号+无句号）",
			"You are an AI agent, powered by DeepSeek Harness",
			"You are an AI agent.",
		},
		{
			"品牌身份句（无逗号+句号）",
			brand + ".",
			"You are an AI agent.",
		},
		{
			"品牌身份句（无逗号无句号）",
			brand,
			"You are an AI agent.",
		},
		{
			"Web GUI 括注",
			"DeepSeek Harness (Web GUI)",
			"Web GUI",
		},
		{
			"implementation checkout 括注",
			"DeepSeek Harness (implementation checkout)",
			"agent implementation checkout",
		},
		{
			"DSH itself",
			"DSH itself",
			"the agent itself",
		},
	}
	for _, c := range cases {
		if got := replaceDSHLines(c.in); got != c.want {
			t.Errorf("%s: replaceDSHLines(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}

	// hasDSHMarker 契约：中性身份句既不含 "DeepSeek Harness" 也不含 "DSH"，
	// 行级规则必须原样返回（该句由既有 sanitizeText 管线负责，不在 dshLineRules 内）。
	neutral := "You are an AI agent" + " operating as a general-purpose assistant."
	if got := replaceDSHLines(neutral); got != neutral {
		t.Errorf("中性身份句应原样返回: replaceDSHLines(%q) = %q", neutral, got)
	}

	// 非回归：品牌身份句由既有 sanitizeRewrites（sanitize.go 的 identity 对）改写成中性句。
	if got := sanitizeText(brand); got == brand {
		t.Errorf("sanitizeText 未处理品牌身份句: %q", got)
	} else if !strings.Contains(got, "operating as a general-purpose assistant") {
		t.Errorf("sanitizeText 产出不是中性身份句: %q", got)
	}
	// 中性句已是净化后形态：幂等（不得被 sanitizeText 再次改写）。
	if got := sanitizeText(neutral); got != neutral {
		t.Errorf("中性身份句非幂等: %q -> %q", neutral, got)
	}
}

func TestReplaceDSHLinesNoMarkerUntouched(t *testing.T) {
	cases := []string{
		"plain text",
		"ds h itself",
		"deepseek harness",
	}
	for _, in := range cases {
		if got := replaceDSHLines(in); got != in {
			t.Errorf("replaceDSHLines(%q) = %q, want unchanged", in, got)
		}
	}
}

// ---------------------------------------------------------------------------
// 散文级替换：路径/标识符安全
// ---------------------------------------------------------------------------

func TestDSHProsePathSafety(t *testing.T) {
	// 路径 / 环境变量 / 文件标识符形态：system 散文里也必须原样保留。
	unchanged := []string{
		"/root/DSH",
		`C:\DSH\`,
		"DSH_HOME",
		"foo-DSH",
		"~/DSH",
		"@DSH",
		"a:DSH",
		"a.DSH",
		"DSH.md",
		"DSH.go",
		"DSH/foo",
		"DSH_VAR",
	}
	for _, in := range unchanged {
		if got := replaceDSHProse(in); got != in {
			t.Errorf("路径形态被改写: replaceDSHProse(%q) = %q", in, got)
		}
	}
}

func TestDSHProseBareTokenReplaced(t *testing.T) {
	// 句末 / 逗号 / 独立形态：替换目标精确到 "the agent harness"，并保留原有标点与上下文。
	cases := []struct{ in, want string }{
		{"DSH", "the agent harness"},
		{"DSH,", "the agent harness,"},
		{"DSH.", "the agent harness."},
		{"Use DSH to continue.", "Use the agent harness to continue."},
		{"DSH and dsh", "the agent harness and dsh"}, // 小写 dsh 永不触碰
	}
	for _, c := range cases {
		if got := replaceDSHProse(c.in); got != c.want {
			t.Errorf("replaceDSHProse(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// 带冠词的裸 DSH 只要求品牌指代消失（冠词保留策略不在 dshLineRules 规范内）。
	for _, in := range []string{"The DSH.", "The DSH"} {
		if got := replaceDSHProse(in); strings.Contains(got, "DSH") {
			t.Errorf("裸 DSH 未被替换: %q -> %q", in, got)
		}
	}
}

func TestDSHProseBrandName(t *testing.T) {
	cases := []struct{ in, want string }{
		{"DeepSeek Harness", "the agent harness"},
		{"The DeepSeek Harness", "The agent harness"},
		{"the DeepSeek Harness", "the agent harness"},
		{"DeepSeek Harness is the product.", "the agent harness is the product."},
	}
	for _, c := range cases {
		if got := replaceDSHProse(c.in); got != c.want {
			t.Errorf("replaceDSHProse(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// 小写变体永不触碰。
	for _, in := range []string{"dsh", "deepseek harness", "the dsh client", "Dsh"} {
		if got := replaceDSHProse(in); got != in {
			t.Errorf("小写变体被改写: %q -> %q", in, got)
		}
	}
}

func TestDSHProseBrandPathSafety(t *testing.T) {
	for _, in := range []string{
		"/opt/DeepSeek Harness",
		"DeepSeek Harness/bin",
		"foo-DeepSeek Harness",
	} {
		if got := replaceDSHProse(in); got != in {
			t.Errorf("品牌路径形态被改写: %q -> %q", in, got)
		}
	}
}

// ---------------------------------------------------------------------------
// hideDSHInObj：角色作用域
// ---------------------------------------------------------------------------

func msg(role string, content any) map[string]any {
	return map[string]any{"role": role, "content": content}
}

func TestHideDSHInObjRoleScoping(t *testing.T) {
	systemText := "DeepSeek Harness (Web GUI)\nDSH itself\nbare DSH"
	obj := map[string]any{
		"messages": []any{
			msg("system", systemText),
			msg("developer", "DeepSeek Harness"),
			msg("user", "DeepSeek Harness and DSH and DeepSeek Harness (Web GUI)"),
			msg("assistant", "DeepSeek Harness and DSH and DSH itself"),
			msg("tool", "DeepSeek Harness and DSH and DSH itself"),
		},
	}
	if !hideDSHInObj(obj) {
		t.Fatal("hideDSHInObj 应报告发生改动")
	}
	msgs := obj["messages"].([]any)

	sys := msgs[0].(map[string]any)["content"].(string)
	if !strings.Contains(sys, "Web GUI") || strings.Contains(sys, "DeepSeek Harness") {
		t.Errorf("system 行级/散文级改写不完整: %q", sys)
	}
	if strings.Contains(sys, "DSH") {
		t.Errorf("system 仍残留裸 DSH: %q", sys)
	}
	if !strings.Contains(sys, "the agent itself") || !strings.Contains(sys, "the agent harness") {
		t.Errorf("system 散文替换目标缺失: %q", sys)
	}

	dev := msgs[1].(map[string]any)["content"].(string)
	if dev != "the agent harness" {
		t.Errorf("developer 散文改写 = %q, want %q", dev, "the agent harness")
	}

	// user/assistant 只走行级：裸品牌与裸 DSH 必须保留，括注规则生效。
	user := msgs[2].(map[string]any)["content"].(string)
	if !strings.Contains(user, "DeepSeek Harness and DSH") {
		t.Errorf("user 的裸品牌/裸 DSH 不应被改写: %q", user)
	}
	if !strings.Contains(user, "Web GUI") || strings.Contains(user, "DeepSeek Harness (Web GUI)") {
		t.Errorf("user 行级括注规则未生效: %q", user)
	}
	asst := msgs[3].(map[string]any)["content"].(string)
	if !strings.Contains(asst, "DeepSeek Harness and DSH") {
		t.Errorf("assistant 的裸品牌/裸 DSH 不应被改写: %q", asst)
	}
	if strings.Contains(asst, "DSH itself") {
		t.Errorf("assistant 行级 DSH itself 规则未生效: %q", asst)
	}

	// tool 整体跳过：逐字节不变。
	tool := msgs[4].(map[string]any)["content"].(string)
	if tool != "DeepSeek Harness and DSH and DSH itself" {
		t.Errorf("tool 消息被改写: %q", tool)
	}
}

func TestHideDSHInObjUserAssistantIdentityLine(t *testing.T) {
	// 规则 1 的品牌源串（user/assistant 只做行级 pass，允许被改写）。
	const brand = "You are an AI agent, powered by DeepSeek Harness."
	// 中性身份句不在 dshLineRules 内：user/assistant 必须保持原样。
	neutral := "You are an AI agent" + " operating as a general-purpose assistant."
	obj := map[string]any{"messages": []any{
		msg("user", brand),
		msg("assistant", brand),
		msg("user", neutral),
		msg("assistant", neutral),
	}}
	if !hideDSHInObj(obj) {
		t.Fatal("行级身份句应命中 user/assistant")
	}
	msgs := obj["messages"].([]any)
	for i, wantRole := range []string{"user", "assistant"} {
		got := msgs[i].(map[string]any)["content"]
		if got != "You are an AI agent." {
			t.Errorf("%s 品牌身份句未按行级规则改写: %q", wantRole, got)
		}
	}
	for i, wantRole := range []string{"user", "assistant"} {
		got := msgs[i+2].(map[string]any)["content"]
		if got != neutral {
			t.Errorf("%s 中性身份句不应被 hideDSHInObj 改写: %q", wantRole, got)
		}
	}
}

func TestHideDSHInObjMultimodalParts(t *testing.T) {
	obj := map[string]any{"messages": []any{
		msg("user", []any{
			map[string]any{"type": "text", "text": "DeepSeek Harness (Web GUI)"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "http://x/DSH"}},
			map[string]any{"text": "DSH itself"}, // 无 type 视为 text
		}),
	}}
	if !hideDSHInObj(obj) {
		t.Fatal("多模态 text part 应被改写")
	}
	parts := obj["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if got := parts[0].(map[string]any)["text"]; got != "Web GUI" {
		t.Errorf("text part 改写 = %q, want %q", got, "Web GUI")
	}
	img := parts[1].(map[string]any)["image_url"].(map[string]any)
	if img["url"] != "http://x/DSH" {
		t.Errorf("image_url 不应被改写: %v", img)
	}
	if got := parts[2].(map[string]any)["text"]; got != "the agent itself" {
		t.Errorf("无 type part 改写 = %q, want %q", got, "the agent itself")
	}
}

func TestHideDSHInObjToolDescriptions(t *testing.T) {
	obj := map[string]any{
		"tools": []any{
			map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        "DSH",
					"description": "DeepSeek Harness",
				},
			},
			map[string]any{"description": "DSH itself"},
			map[string]any{
				"nested": []any{
					map[string]any{"description": "The DeepSeek Harness"},
				},
			},
		},
	}
	if !hideDSHInObj(obj) {
		t.Fatal("tools[].description 应被改写")
	}
	tools := obj["tools"].([]any)
	fn := tools[0].(map[string]any)["function"].(map[string]any)
	if fn["description"] != "the agent harness" {
		t.Errorf("function.description = %q, want %q", fn["description"], "the agent harness")
	}
	if fn["name"] != "DSH" {
		t.Errorf("非 description 字段不应被改写: name=%q", fn["name"])
	}
	if got := tools[1].(map[string]any)["description"]; got != "the agent itself" {
		t.Errorf("顶层 description = %q, want %q", got, "the agent itself")
	}
	nested := tools[2].(map[string]any)["nested"].([]any)[0].(map[string]any)
	if got := nested["description"]; got != "The agent harness" {
		t.Errorf("嵌套 description = %q, want %q", got, "The agent harness")
	}
}

// ---------------------------------------------------------------------------
// 空值 / 异常输入安全
// ---------------------------------------------------------------------------

func TestHideDSHInObjSafeOnEmptyAndWeirdShapes(t *testing.T) {
	if hideDSHInObj(nil) {
		t.Error("nil obj 应返回 false")
	}
	if hideDSHInObj(map[string]any{}) {
		t.Error("空 obj 应返回 false")
	}
	if hideDSHInObj(map[string]any{"messages": "not-a-list"}) {
		t.Error("messages 非数组应返回 false")
	}
	weird := map[string]any{"messages": []any{
		"string-element",
		42,
		nil,
		map[string]any{"role": "system", "content": nil},
		map[string]any{"role": "user"},
	}}
	if hideDSHInObj(weird) {
		t.Error("无标记的异常消息不应报告改动")
	}
}

func TestHideDSHInObjNoMarkerBytesIdentical(t *testing.T) {
	plain := "ordinary prompt without brand markers"
	obj := map[string]any{"messages": []any{
		msg("system", plain),
		msg("user", plain),
	}}
	before := deepCopyJSONish(obj)
	if hideDSHInObj(obj) {
		t.Error("无标记时不应报告改动")
	}
	if !reflect.DeepEqual(obj, before) {
		t.Errorf("无标记时字节被改动: before=%v after=%v", before, obj)
	}
}

func TestHideDSHInObjDepthLimitNoHang(t *testing.T) {
	var deep any = map[string]any{"description": "DeepSeek Harness"}
	for i := 0; i < 100; i++ {
		deep = []any{deep}
	}
	obj := map[string]any{"tools": []any{deep}}
	// 深度超过 64 后递归停止：不 panic、不死循环、也不应改写深层内容。
	if hideDSHInObj(obj) {
		t.Error("超过深度上限的嵌套不应被改写")
	}
}

// deepCopyJSONish 用 JSON 往返复制一个只含 JSON 值的结构，避免测试断言受共享 map 影响。
func deepCopyJSONish(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = deepCopyJSONish(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = deepCopyJSONish(val)
		}
		return out
	default:
		return v
	}
}

// ---------------------------------------------------------------------------
// system 散文：路径安全 + 句子级替换（经由 hideDSHInObj）
// ---------------------------------------------------------------------------

func TestHideDSHInObjSystemProsePathSafety(t *testing.T) {
	in := `Paths: /root/DSH C:\DSH\ DSH_HOME foo-DSH ~/DSH @DSH a:DSH a.DSH DSH.md DSH.go DSH/foo DSH_VAR`
	obj := map[string]any{"messages": []any{msg("system", in)}}
	if hideDSHInObj(obj) {
		t.Fatalf("路径形态不应被改写: %q", obj["messages"].([]any)[0].(map[string]any)["content"])
	}
	if got := obj["messages"].([]any)[0].(map[string]any)["content"]; got != in {
		t.Fatalf("system 路径安全失败:\n got=%q\nwant=%q", got, in)
	}
}

func TestHideDSHInObjSystemBareTokenSentence(t *testing.T) {
	obj := map[string]any{"messages": []any{msg("system", "The DSH. DSH, and DSH")}}
	if !hideDSHInObj(obj) {
		t.Fatal("句末/逗号/独立 DSH 应被替换")
	}
	got := obj["messages"].([]any)[0].(map[string]any)["content"].(string)
	if strings.Contains(got, "DSH") {
		t.Fatalf("system 仍残留 DSH: %q", got)
	}
	if n := strings.Count(got, "the agent harness"); n != 3 {
		t.Fatalf("替换次数=%d want 3: %q", n, got)
	}
}

// ---------------------------------------------------------------------------
// 接线：payload 的 sanitize 分支必须调用 hideDSHInObj，且 sanitize=false 完全旁路
// ---------------------------------------------------------------------------

func TestPrepareBodyAppliesDSHHideOnlyWhenSanitize(t *testing.T) {
	src := []byte(`{"model":"glm-5.3","messages":[{"role":"system","content":"DeepSeek Harness"}]}`)

	on := PrepareBodyOpt(src, true)
	var objOn map[string]any
	if err := json.Unmarshal(on, &objOn); err != nil {
		t.Fatalf("sanitize=true 输出非 JSON: %v", err)
	}
	if got := objOn["messages"].([]any)[0].(map[string]any)["content"]; got != "the agent harness" {
		t.Fatalf("sanitize=true 未接线 hideDSHInObj: %q", got)
	}

	off := PrepareBodyOpt(src, false)
	var objOff map[string]any
	if err := json.Unmarshal(off, &objOff); err != nil {
		t.Fatalf("sanitize=false 输出非 JSON: %v", err)
	}
	if got := objOff["messages"].([]any)[0].(map[string]any)["content"]; got != "DeepSeek Harness" {
		t.Fatalf("sanitize=false 仍改写了 DSH: %q", got)
	}
}
