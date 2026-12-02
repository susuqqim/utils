// thinking.go DeepSeek 思维链开启：出站请求体注入 thinking:{type:"enabled"} + 默认档位。
//
// 根因（issue #43，Hermes 逆向官方客户端 codebuddy.js 已确认）：
// 官方客户端对 deepseek 系模型标记 thinkingFormat:"deepseek" + requiresReasoningContentOnAssistantMessages，
// 发请求时「开思考」必须显式带 thinking:{type:"enabled"}，否则上游默认按不思考应答
// （思维链不返回）。网关 payload 层此前完全不感知该字段，透传请求没有这个开关
// → 上游不给思维链；glm/kimi 走其他 thinkingFormat（qwen 系 enable_thinking 或默认开）所以正常。
//
// 打回修复（Hermes #43 验收实测）：
//
//	thinking.type=enabled 单一字段不足——真实上游 deepseek-v4-flash 对「不带 reasoning_effort」的裸请求
//	仍然按不思考应答（reasoning_content 长度 0），带 reasoning_effort:high 才有思维链。
//	逆向 codebuddy.js 证实：isThinkingEnabled = !!(reasoning_summary || reasoning_effort || reasoning?.effort)，
//	case "deepseek" 的 enabled 分支在实际出站里同时保留 reasoning_effort，官方「开思考」= thinking.type:enabled
//	+ 某档 effort；默认档来自 reasoning.defaultEffort ?? 兜底 "high"（configure thinking 无来源时 warn fallback to 'high'）。
//
// 行为对齐官方客户端（两路组合）：
//   - thinking.type 已显式 enabled / disabled → 客户端显式控制，绝不覆盖；disabled 时照抄 case 行为
//     删 reasoning_effort（snake/camel 双字段）。enabled 但缺 effort → 补默认档（官方 configure 行为）。
//   - 无 thinking / thinking.type 空 / 已有 reasoning_effort → 注入 {type:"enabled"} + 补默认档。
//   - 显式 reasoning_effort 一律不覆盖、不降级（降级交给 payload.go normalizeReasoningEffort）。
//   - 非 deepseek 模型（glm/kimi/qwen 等）→ 零改动。
package upstream

import (
	"strings"
)

// defaultDeepSeekEffort 默认档位拉满至 "max"（充分释放推理模型能力）。
// 补入后走 normalizeReasoningEffort 降级管线：模型支持 max 则保持 max，
// 不支持 max 时自动落到 ≤max 的最高支持档（如 deepseek-v4-flash 落到 high）。
const defaultDeepSeekEffort = "max"

// smallThinkingBudget 小输出预算阈值：max_tokens ≤ 该值视为「单轮小任务」，
// 不注入默认思考开关（见 injectThinking）。
//
// 背景：Claude Code / 标题生成等客户端会发 max_tokens=1024 以内的探针式短请求，
// 这类请求不需要思维链，注入 thinking.type=enabled + 默认 effort 会白烧推理 token，
// 还会让单轮短请求触发 backfillReasoningContent 的 reasoning 占位（上游对
// 短输出请求的 reasoning 校验更严）。客户端显式传 thinking.type 或 effort 时
// 仍然尊重其意图（见 injectThinking 分支顺序）。
const smallThinkingBudget = 1024

// isSmallOutputBudget 判断输出预算是否落在 (0, smallThinkingBudget]。
// 复用 maxTokensAsFloat 的三型兼容（float64/int64/int）；缺失、非数值、
// <=0（含 -1「不限」语义）与超阈值一律 false，保持既有注入行为不变。
func isSmallOutputBudget(obj map[string]any) bool {
	v, ok := maxTokensAsFloat(obj)
	return ok && v > 0 && v <= smallThinkingBudget
}

// hasExplicitEffort 判断客户端是否**确实**指定了思考档位：
// reasoning_effort / reasoningEffort 顶层字段，或 reasoning.effort。
// 仅非空 string（TrimSpace 后非空）才算显式要求——客户端序列化常带
// `reasoning_effort: ""` / `null` / `reasoning: {"effort": ""}` 的占位值，
// 按「键存在」判定会误以为用户要开思考，击穿小预算跳过逻辑（QA-A2 P3-2）。
func hasExplicitEffort(obj map[string]any) bool {
	if isNonEmptyEffort(obj["reasoning_effort"]) {
		return true
	}
	if isNonEmptyEffort(obj["reasoningEffort"]) {
		return true
	}
	if r, ok := obj["reasoning"].(map[string]any); ok {
		if isNonEmptyEffort(r["effort"]) {
			return true
		}
	}
	return false
}

// isNonEmptyEffort 档位值是否为可用的非空 string（空串/纯空白/null/非字符串均不算）。
func isNonEmptyEffort(v any) bool {
	s, ok := v.(string)
	return ok && strings.TrimSpace(s) != ""
}

// isDeepSeekModel 模型名以 deepseek 为前缀（不区分大小写）。
// 覆盖 deepseek-v4.1-flash / deepseek-v4-pro / deepseek-r1 等变体；
// 前缀匹配对齐官方 thinkingFormat:"deepseek" 的判定口径，避免漏注。
func isDeepSeekModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "deepseek")
}

// isReasoningModel 判定模型是否属于已知支持/需要思维链的推理模型家族。
func isReasoningModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	return strings.HasPrefix(m, "deepseek") ||
		strings.HasPrefix(m, "glm-5.3") ||
		strings.HasPrefix(m, "kimi-k3") ||
		strings.HasPrefix(m, "kimi-k2.7") ||
		strings.HasPrefix(m, "kimi-k2.8") ||
		strings.HasPrefix(m, "hy4") ||
		strings.HasPrefix(m, "hy3-preview") ||
		strings.HasPrefix(m, "minimax-m3")
}

// backfillReasoningContent DeepSeek 多轮一致性：保证每条 assistant 消息带
// reasoning_content 字段且值为 string——即 requiresReasoningContentOnAssistantMessages
// （官方客户端 matches 规则，issue #165 对齐官方 apply 门控）。
//
// 门控（对齐官方 ReasoningContentBackfillRule：thinkingEnabled || hasTrace），
// thinkingEnabled 取自注入后请求体的 thinking.type == "enabled"（injectThinking 先行，
// payload.go 管线顺序已保证；本网关对 deepseek 无条件注入 enabled，等价于非 disabled 一律补）：
//   - 非 deepseek 模型 → 零改动（isDeepSeekModel 闸不动）。
//   - deepseek + enabled（含 L1 注入后）→ 每条 assistant 保证 reasoning_content 是
//     string：已有 string 原样保留（不覆盖）；reasoning 是非空 string 且 rc 非 string →
//     复制 reasoning 值；两者皆无 → 补空串 ""。第三方客户端丢推理回传（零痕迹）形态
//     下官方本就补，网关此前只移植了 hasTrace 半边（issue #165 修复点）。
//   - deepseek + disabled + 无痕迹 → 零改动（官方 thinkingEnabled=false 且 ec=false → 不补）。
//   - deepseek + disabled + 有痕迹 → 照补（官方 hasTrace 半边，双方一致）。
//
// 归一化对齐官方 "string"!=typeof 语义：reasoning_content 为 null/数字等非 string
// 值时不算「已有」，落补 ""/复制分支（旧代码键存在即跳过，null 会被当「已有」漏补）。
// hasTrace = 会话内任一消息带非空 reasoning（string）或已有 reasoning_content 字段
// （比官方仅扫 assistant 的口径宽，只影响 disabled 分支，装饰性差异）。
func backfillReasoningContent(obj map[string]any) {
	model, _ := obj["model"].(string)
	if !isDeepSeekModel(model) {
		return
	}
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return
	}
	// thinkingEnabled 半边：读注入后的 thinking.type（与官方 el.thinkingEnabled 对应）。
	thinkingEnabled := false
	if th, ok := obj["thinking"].(map[string]any); ok {
		if typ, _ := th["type"].(string); strings.EqualFold(strings.TrimSpace(typ), "enabled") {
			thinkingEnabled = true
		}
	}
	// hasTrace 半边：检测是否有任何 reasoning 痕迹（非空 reasoning 或已有 reasoning_content）。
	hasTrace := false
	for _, mm := range msgs {
		msg, ok := mm.(map[string]any)
		if !ok {
			continue
		}
		if r, ok := msg["reasoning"].(string); ok && r != "" {
			hasTrace = true
			break
		}
		if _, ok := msg["reasoning_content"]; ok {
			hasTrace = true
			break
		}
	}
	if !thinkingEnabled && !hasTrace {
		return
	}
	// 第二遍：所有 assistant 消息补/复制 reasoning_content 字段，并镜像保证
	// reasoning 字段存在且非空（issue #165 追评——部分账号/租户对 thinking 形态
	// 校验 len(reasoning)>0：缺失/null/空串 400，空白串 200；官方 CLI 本就给
	// assistant 挂上一轮 reasoning 文本，见 itemsToMessages 的 applyPendingReasoning）。
	// 跳过条件只认 string（官方 "string"!=typeof 才动手）：null/数字归一化。
	//   - reasoning 已是非空 string → 不动；
	//   - rc 是非空 string → 镜像写入 rc 值（两字段最终都存在且非空）；
	//   - 两者皆无/皆空 → 补单个空格 " "（上游 len>0 不 trim：空白串过闸、空串
	//     不过——空白串占位有官方 Moonshot 规则 "-" 同款先例，且对模型上下文
	//     无语义影响：该字段是透传校验位非内容消费位）。
	for _, mm := range msgs {
		msg, ok := mm.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)
		if role != "assistant" {
			continue
		}
		rc, hasRC := msg["reasoning_content"].(string)
		if hasRC {
			// rc 已有 string → 不覆盖（原有语义保留）。
		} else if r, ok := msg["reasoning"].(string); ok {
			rc = r
			msg["reasoning_content"] = rc
		} else {
			rc = ""
			msg["reasoning_content"] = rc
		}
		// 镜像：reasoning 缺失/null/空串 → 归一化（非空 rc 优先，皆无补 " "）。
		if r, ok := msg["reasoning"].(string); ok && r != "" {
			continue // 已非空 → 不覆盖
		}
		if rc != "" {
			msg["reasoning"] = rc
		} else {
			msg["reasoning"] = " "
		}
	}
}

// normalizeNonDeepSeekReasoning 跨模型 reasoning 字段统一：
// WorkBuddy 上游对非 DeepSeek 模型**丢弃** reasoning_content、只消费 reasoning，
// 而多数 OpenAI 兼容客户端只回传 reasoning_content（或 reasoning_details），
// 多轮工具调用的思维链因此在非 DeepSeek 模型上整段丢失（模型下一轮看不到自己上一轮
// 的推理，长链任务上下文劣化）。
//
// 处理口径：
//   - DeepSeek 模型 → 直接返回。DeepSeek 走 backfillReasoningContent 的完整语义
//     （reasoning_content + reasoning 双字段镜像，issue #165），本函数零改动。
//   - 非 DeepSeek：逐条 assistant 消息提取思考文本（reasoning_content 优先；否则拼接
//     reasoning_details[].text/summary），写入缺失/空的 reasoning，然后删除
//     reasoning_content 与 reasoning_details（上游不认这两个字段，留着纯噪声）。
//
// 消息两个字段都不含时跳过（无思考痕迹，恒等改写）。
func normalizeNonDeepSeekReasoning(obj map[string]any) {
	model, _ := obj["model"].(string)
	if isDeepSeekModel(model) {
		return
	}
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return
	}
	for _, mm := range msgs {
		msg, ok := mm.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := msg["role"].(string); role != "assistant" {
			continue
		}
		rc, hasRC := msg["reasoning_content"]
		rd, hasRD := msg["reasoning_details"]
		if !hasRC && !hasRD {
			continue
		}
		extracted := ""
		if s, ok := rc.(string); ok && s != "" {
			extracted = s
		} else if parts, ok := rd.([]any); ok {
			var b strings.Builder
			for _, part := range parts {
				m, ok := part.(map[string]any)
				if !ok {
					continue
				}
				if t, ok := m["text"].(string); ok && t != "" {
					b.WriteString(t)
					continue
				}
				if t, ok := m["summary"].(string); ok && t != "" {
					b.WriteString(t)
				}
			}
			extracted = b.String()
		}
		// reasoning 已是非空 string → 不覆盖（客户端显式给的优先）。
		cur, _ := msg["reasoning"].(string)
		if extracted != "" && cur == "" {
			msg["reasoning"] = extracted
		}
		delete(msg, "reasoning_content")
		delete(msg, "reasoning_details")
	}
}

// injectThinking 按思维链开关规则改写请求体：
//   - 仅对推理模型（deepseek、glm-5.3、kimi-k3、hy4 等）生效，普通模型零改动。
//   - DeepSeek 专属：官方客户端出站强依赖 thinking.type=enabled 开关。
//   - 推理模型通用：缺 effort 档位时补默认最高档 "max"，随后交由 normalizeReasoningEffort 降级管线。
//   - 显式 thinking.type="disabled" 时严格尊重关闭意图，删除 reasoning_effort 并退出。
//   - 小输出预算（max_tokens ∈ (0,1024]）且客户端未显式指定 thinking.type / effort
//     时跳过默认注入（单轮短请求不烧推理、不触发 reasoning 回填），见 isSmallOutputBudget。
func injectThinking(obj map[string]any) {
	model, _ := obj["model"].(string)
	if !isReasoningModel(model) {
		return
	}
	th, ok := obj["thinking"].(map[string]any)
	typ := ""
	if ok {
		typ, _ = th["type"].(string)
		typ = strings.TrimSpace(typ)
	}
	// 显式控制分支：type 非空（enabled/disabled 均为明确意图）→ 不改 type。
	if typ != "" {
		if strings.EqualFold(typ, "disabled") {
			delete(obj, "reasoning_effort")
			delete(obj, "reasoningEffort")
			return // disabled：关思考且不带任何 effort（照抄客户端 case 行为）
		}
		ensureDeepSeekEffort(obj) // 显式 enabled 缺 effort → 补默认档
		return
	}
	// 无显式 thinking.type 时：小输出预算且客户端未显式要 effort → 不注入默认思考。
	// （max_completion_tokens 已由 normalizeMaxTokens 映射为 max_tokens，管线顺序保证。）
	if !hasExplicitEffort(obj) && isSmallOutputBudget(obj) {
		return
	}
	// 仅 deepseek 系在官方客户端出站时强依赖 thinking.type=enabled
	if isDeepSeekModel(model) {
		if !ok {
			obj["thinking"] = map[string]any{"type": "enabled"}
		} else {
			th["type"] = "enabled"
		}
	}
	ensureDeepSeekEffort(obj)
}

// ensureDeepSeekEffort 保证出站带一个有效 effort 档位（snake 优先，camel 兜底）：
//   - 先清理占位：任一字段存在但不是非空 string（空串/纯空白/null/非字符串）→
//     始终删除该占位字段，避免「有效 camel + 空 snake」双字段或空值出站；
//   - 清理后任一字段仍有效 → 原样保留（纯 camel 输入不新增 snake，降级交给
//     normalizeReasoningEffort）；
//   - 否则若 reasoning.effort 是有效非空 string → 提升/复制为顶层
//     reasoning_effort（客户端显式档位绝不被默认 max 覆盖，同时仍走后续合规降级）；
//   - 二者皆无 → 补默认档 defaultDeepSeekEffort。
func ensureDeepSeekEffort(obj map[string]any) {
	if v, ok := obj["reasoning_effort"]; ok && !isNonEmptyEffort(v) {
		delete(obj, "reasoning_effort")
	}
	if v, ok := obj["reasoningEffort"]; ok && !isNonEmptyEffort(v) {
		delete(obj, "reasoningEffort")
	}
	if isNonEmptyEffort(obj["reasoning_effort"]) || isNonEmptyEffort(obj["reasoningEffort"]) {
		return
	}
	if r, ok := obj["reasoning"].(map[string]any); ok && isNonEmptyEffort(r["effort"]) {
		obj["reasoning_effort"] = r["effort"]
		return
	}
	obj["reasoning_effort"] = defaultDeepSeekEffort
}
