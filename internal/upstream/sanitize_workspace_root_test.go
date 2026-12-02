package upstream

import (
	"encoding/json"
	"strings"
	"testing"
)

// 【2026-11-27 上游 11128 内容/通道审核】DSH 的 system prompt 里有
// `Relative paths resolve from the workspace root; ...` 这类路径说明句，
// 上游按逐字匹配拦截。规则只在 system/developer 的 content 上把
// "workspace root" 改成 "root of the workspace"（语义不变）。
// 本文件钉住四条边界：system/developer 必改、非 system 一律不动、
// 多模态只动 text part、端到端与开关行为。
const dshWorkspaceRootSentence = "Relative paths resolve from the workspace root; absolute paths point to files or directories on the host."

// 仅 system/developer 命中的最小句子（不含任何全局 sanitizeRewrites 触发串，
// 便于断言"唯一被改动的只有 workspace root 这一处"）。
const workspaceRootSentence = "Relative paths resolve from the workspace root."

// system 纯字符串 content：原文被改写、指纹消失、中性表述存在、二次净化幂等。
func TestWorkspaceRootSystemContentRewritten(t *testing.T) {
	msgs := []any{map[string]any{"role": "system", "content": dshWorkspaceRootSentence}}

	if !sanitizeMessages(msgs) {
		t.Fatal("sanitizeMessages 未报告任何改动 —— system 的 workspace root 规则未生效")
	}
	got, _ := msgs[0].(map[string]any)["content"].(string)
	if got == dshWorkspaceRootSentence {
		t.Fatalf("改写后与原文逐字节相同：%q", got)
	}
	if strings.Contains(got, "workspace root") {
		t.Errorf("改写后仍残留指纹 %q：%q", "workspace root", got)
	}
	if !strings.Contains(got, "root of the workspace") {
		t.Errorf("改写后缺少中性表述 %q：%q", "root of the workspace", got)
	}

	// 幂等：第二次调用必须逐字节一致且 changed == false（否则每轮请求都在抖动）。
	if again := sanitizeMessages(msgs); again {
		t.Error("二次净化仍报告 changed=true —— 非幂等")
	}
	if got2, _ := msgs[0].(map[string]any)["content"].(string); got2 != got {
		t.Fatalf("非幂等：%q -> %q", got, got2)
	}
}

// developer 是 system 的别名（OpenAI 新规范）：大小写/首尾空白变体同样要改写，
// role 字段本身不被改动（归一化是 normalizeRoles 的职责，不在这里做）。
func TestWorkspaceRootDeveloperRoleRewritten(t *testing.T) {
	for _, role := range []string{"developer", " Developer ", "DEVELOPER"} {
		msgs := []any{map[string]any{"role": role, "content": workspaceRootSentence}}
		if !sanitizeMessages(msgs) {
			t.Fatalf("role=%q 未触发改写", role)
		}
		got, _ := msgs[0].(map[string]any)["content"].(string)
		if strings.Contains(got, "workspace root") {
			t.Errorf("role=%q 仍残留指纹：%q", role, got)
		}
		if !strings.Contains(got, "root of the workspace") {
			t.Errorf("role=%q 缺少中性表述：%q", role, got)
		}
		if gotRole, _ := msgs[0].(map[string]any)["role"].(string); gotRole != role {
			t.Errorf("role 被意外改写：%q -> %q", role, gotRole)
		}
	}
}

// 角色判定口径：忽略大小写与首尾空白，只认 system/developer，不误伤近似值。
func TestIsSystemOrDeveloperRole(t *testing.T) {
	for _, role := range []string{"system", " SYSTEM ", "System", "developer", " Developer ", "DEVELOPER"} {
		if !isSystemOrDeveloperRole(role) {
			t.Errorf("isSystemOrDeveloperRole(%q) = false, want true", role)
		}
	}
	for _, role := range []string{"", "user", "assistant", "tool", "systems", "systemic", "dev"} {
		if isSystemOrDeveloperRole(role) {
			t.Errorf("isSystemOrDeveloperRole(%q) = true, want false", role)
		}
	}
}

// system 多模态 content：只改 text part 的 text，image_url 等非 text part 逐字段原样。
func TestWorkspaceRootSystemMultimodalTextPartOnly(t *testing.T) {
	const imgURL = "data:image/png;base64,AAAA"
	imgPart := map[string]any{
		"type":      "image_url",
		"image_url": map[string]any{"url": imgURL},
	}
	msgs := []any{map[string]any{"role": "system", "content": []any{
		map[string]any{"type": "text", "text": workspaceRootSentence},
		imgPart,
	}}}

	if !sanitizeMessages(msgs) {
		t.Fatal("多模态 system content 未触发改写")
	}
	parts, _ := msgs[0].(map[string]any)["content"].([]any)
	if len(parts) != 2 {
		t.Fatalf("part 数量被改动：%d", len(parts))
	}
	txt, _ := parts[0].(map[string]any)["text"].(string)
	if strings.Contains(txt, "workspace root") || !strings.Contains(txt, "root of the workspace") {
		t.Errorf("text part 未被改写：%q", txt)
	}
	img, _ := parts[1].(map[string]any)
	if img["type"] != "image_url" {
		t.Errorf("image part 的 type 被改动：%v", img["type"])
	}
	if u, _ := img["image_url"].(map[string]any); u["url"] != imgURL {
		t.Errorf("image_url 被改动：%v", img["image_url"])
	}
}

// 防误伤负例：user/assistant/tool 的 content、tool_calls 参数、思维链字段里的
// "workspace root" 必须一个字节都不动（整包 JSON 逐字节比对）。
func TestWorkspaceRootNonSystemPreserved(t *testing.T) {
	const (
		keep = workspaceRootSentence
		args = `{"cwd":"the workspace root"}`
	)
	msgs := []any{
		map[string]any{"role": "user", "content": keep},
		map[string]any{"role": "assistant", "content": keep,
			"reasoning_content": keep + " [rc]",
			"reasoning":         keep + " [rs]",
			"tool_calls": []any{map[string]any{
				"id": "call_1", "type": "function",
				"function": map[string]any{"name": "Bash", "arguments": args},
			}},
		},
		map[string]any{"role": "tool", "tool_call_id": "call_1", "content": keep},
	}
	before, err := json.Marshal(msgs)
	if err != nil {
		t.Fatal(err)
	}

	if sanitizeMessages(msgs) {
		t.Error("非 system 角色不应产生任何改动")
	}
	after, err := json.Marshal(msgs)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("非 system 消息被误伤：\nbefore=%s\nafter =%s", before, after)
	}
	// 显式钉住各字段仍在（防止"整包相同但字段被搬走"这类假绿）。
	for _, s := range []string{
		msgs[0].(map[string]any)["content"].(string),
		msgs[1].(map[string]any)["content"].(string),
		msgs[1].(map[string]any)["reasoning_content"].(string),
		msgs[1].(map[string]any)["reasoning"].(string),
		msgs[1].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"].(string),
		msgs[2].(map[string]any)["content"].(string),
	} {
		if !strings.Contains(s, "workspace root") {
			t.Errorf("被拦串应原样保留，实际为 %q", s)
		}
	}
}

// 端到端：PrepareBodyOptWithEfforts 在 sanitize=true 时改写 system 与 developer，
// 但 user/assistant/tool 与 tool_calls 参数原样；sanitize=false 时连 system 也不改。
func TestPrepareBodyOptWorkspaceRootSystemOnly(t *testing.T) {
	const devSentence = "Relative paths resolve from the workspace root; developer variant."
	const userSentence = "Relative paths resolve from the workspace root."
	const toolArgs = `{"cwd":"the workspace root"}`

	buildBody := func() []byte {
		msgs := []any{
			map[string]any{"role": "system", "content": dshWorkspaceRootSentence},
			map[string]any{"role": "developer", "content": devSentence},
			map[string]any{"role": "user", "content": userSentence},
			map[string]any{"role": "assistant", "content": userSentence, "tool_calls": []any{
				map[string]any{"id": "call_1", "type": "function",
					"function": map[string]any{"name": "Bash", "arguments": toolArgs}},
			}},
			map[string]any{"role": "tool", "tool_call_id": "call_1", "content": userSentence},
		}
		raw, err := json.Marshal(map[string]any{"model": "glm-5.3", "messages": msgs})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	parse := func(out []byte) []any {
		var obj map[string]any
		if err := json.Unmarshal(out, &obj); err != nil {
			t.Fatalf("出站请求体不是合法 JSON: %v", err)
		}
		msgs, _ := obj["messages"].([]any)
		if len(msgs) == 0 {
			t.Fatal("出站请求体没有 messages")
		}
		return msgs
	}

	// sanitize=true：两条 system 消息（developer 已被 normalizeRoles 归一）都改写。
	msgs := parse(PrepareBodyOptWithEfforts(buildBody(), true, nil))
	var sysContents []string
	for _, m := range msgs {
		msg, _ := m.(map[string]any)
		role, _ := msg["role"].(string)
		content, _ := msg["content"].(string)
		if role == "system" {
			sysContents = append(sysContents, content)
			if strings.Contains(content, "workspace root") {
				t.Errorf("system 仍残留指纹：%q", content)
			}
			if !strings.Contains(content, "root of the workspace") {
				t.Errorf("system 缺少中性表述：%q", content)
			}
			continue
		}
		switch role {
		case "user", "tool":
			if content != userSentence {
				t.Errorf("role=%s 的 content 被改动：%q", role, content)
			}
		case "assistant":
			if content != userSentence {
				t.Errorf("assistant content 被改动：%q", content)
			}
			tcs, _ := msg["tool_calls"].([]any)
			if len(tcs) != 1 {
				t.Fatalf("tool_calls 数量被改动：%d", len(tcs))
			}
			args, _ := tcs[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
			if args != toolArgs {
				t.Errorf("tool_calls 参数被改动：%q", args)
			}
		default:
			t.Errorf("出现意外角色：%q", role)
		}
	}
	if len(sysContents) != 2 {
		t.Fatalf("system 消息数量应为 2（原 system + developer 归一），实际 %d：%v", len(sysContents), sysContents)
	}

	// sanitize=false：连 system 也不改写（developer 仍会被 normalizeRoles 归一为 system，
	// 这是协议兼容、与 sanitize 开关解耦的既有行为）。
	msgs = parse(PrepareBodyOptWithEfforts(buildBody(), false, nil))
	var contents []string
	for _, m := range msgs {
		msg, _ := m.(map[string]any)
		content, _ := msg["content"].(string)
		if _, ok := msg["content"].(string); ok {
			contents = append(contents, content)
		}
	}
	for _, want := range []string{dshWorkspaceRootSentence, devSentence, userSentence, userSentence, userSentence} {
		found := false
		for _, c := range contents {
			if c == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("sanitize=false 时原文应原样保留，缺少 %q；实际 %v", want, contents)
		}
	}
}
