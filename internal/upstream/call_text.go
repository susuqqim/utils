// call_text.go call-only 模型（kimi-k3.1-pro 系）的空 content 补位。
//
// 背景：该模型回放多轮历史时，凡带 tool_calls 的 assistant 消息都必须有非空 content，
// 客户端常把「只有调用声明、没有正文」的历史存成 content:"" / null / 全空 text 块，
// 原样重放会被上游直接 400 顶死整条会话。网关是最后一道防线：出站前把这类空正文
// 归一成单个空格（对模型上下文无语义影响，只满足上游 len>0 的非空校验，
// 与 thinking.go 补 reasoning " " 占位同一先例）。
package upstream

import "strings"

// callTextSpace call-only 模型空正文的占位符（单个空格，非空但对语义透明）。
const callTextSpace = " "

// isCallTextModel 判定模型是否为 call-only 模型（kimi-k3.1-pro 及其后缀变体）。
// 先剥掉路由前缀（cn/、global/、workbuddy/ 等取最后一个 / 之后的部分），
// 再小写归一：只认精确名 kimi-k3.1-pro 或 kimi-k3.1-pro-* 后缀变体，
// 避免 kimi-k3 / kimi-k3.1 等近名模型被误补位。
func isCallTextModel(model string) bool {
	if i := strings.LastIndex(model, "/"); i >= 0 {
		model = model[i+1:]
	}
	m := strings.ToLower(strings.TrimSpace(model))
	return m == "kimi-k3.1-pro" || strings.HasPrefix(m, "kimi-k3.1-pro-")
}

// isEmptyCallContent 判断 content 是否为「空正文」：
//   - nil / 空串 → 空；
//   - 数组 → 空数组算空；非空数组要求每一项都是 {type:"text", text:""}，
//     任何非 map、非 text 类型、text 缺失/非 string/非空 → 不算空；
//   - 其他类型 → 不算空（宁可漏补，也不覆盖真实内容）。
func isEmptyCallContent(v any) bool {
	switch c := v.(type) {
	case nil:
		return true
	case string:
		return c == ""
	case []any:
		for _, part := range c {
			m, ok := part.(map[string]any)
			if !ok {
				return false
			}
			if typ, _ := m["type"].(string); typ != "text" {
				return false
			}
			txt, ok := m["text"].(string)
			if !ok || txt != "" {
				return false
			}
		}
		return true
	}
	return false
}

// normalizeCallText 给 call-only 模型的空正文 assistant(tool_calls) 消息补单个空格。
// 只处理 assistant 且 tool_calls 非空的条目，纯文本 assistant 不受影响。
// 幂等：补位后 " " 不再算空，二次调用零改动返回 false。
func normalizeCallText(obj map[string]any) bool {
	if obj == nil {
		return false
	}
	model, _ := obj["model"].(string)
	if !isCallTextModel(model) {
		return false
	}
	msgs, _ := obj["messages"].([]any)
	changed := false
	for _, raw := range msgs {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := msg["role"].(string); role != "assistant" {
			continue
		}
		tcs, _ := msg["tool_calls"].([]any)
		if len(tcs) == 0 {
			continue
		}
		if isEmptyCallContent(msg["content"]) {
			msg["content"] = callTextSpace
			changed = true
		}
	}
	return changed
}
