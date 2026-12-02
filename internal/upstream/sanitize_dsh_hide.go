// sanitize_dsh_hide.go —— 出站请求里 DSH / DeepSeek Harness 品牌指代的路径安全隐藏。
//
// 与 sanitize.go 的全局 sanitizeText 不同：这里只处理 DSH 专属指代，且必须避开
// 文件路径 / 环境变量（/root/DSH、C:\DSH、DSH_HOME、DSH.md 等）——Go RE2 没有
// 前后瞻，因此边界判断全部用字节级辅助函数完成。
package upstream

import (
	"regexp"
	"strings"
)

// hasDSHMarker 预检：两个标记都不含时原样返回，普通请求零分配。
func hasDSHMarker(s string) bool {
	return strings.Contains(s, "DeepSeek Harness") || strings.Contains(s, "DSH")
}

// dshLineRules 行级改写（大小写敏感，Magpie 口径）：只做身份句与括注的最小改写。
// 括注规则用捕获组承载括号内文本，$1 才能还原出 "Web GUI" / "implementation checkout"。
var dshLineRules = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`You are an AI agent,? powered by DeepSeek Harness\.?`), "You are an AI agent."},
	{regexp.MustCompile(`DeepSeek Harness \((Web GUI)\)`), "$1"},
	{regexp.MustCompile(`DeepSeek Harness \((implementation checkout)\)`), "agent $1"},
	{regexp.MustCompile(`\bDSH itself\b`), "the agent itself"},
}

// replaceDSHLines 顺序套用 dshLineRules；刻意不做 TrimSpace。
func replaceDSHLines(text string) string {
	if !hasDSHMarker(text) {
		return text
	}
	for _, rule := range dshLineRules {
		text = rule.re.ReplaceAllString(text, rule.repl)
	}
	return text
}

// isWordByte 仅 ASCII 词字节（与 \w 的口径对齐）。
func isWordByte(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '_'
}

// isDSHPathBefore 判断 start 前一个字节是否属于路径/标识符前缀：
// 词字节或 / \ . ~ : @ -。命中说明这是路径片段（/root/DSH、C:\DSH、DSH_HOME 前半）。
func isDSHPathBefore(s string, start int) bool {
	if start <= 0 || start > len(s) {
		return false
	}
	b := s[start-1]
	if isWordByte(b) {
		return true
	}
	switch b {
	case '/', '\\', '.', '~', ':', '@', '-':
		return true
	}
	return false
}

// isDSHPathAfter 判断 end 处后一个字节是否属于路径/标识符后缀：
// 词字节或 / \ @ -；'.' 仅在后随词字节时算（保护 DSH.md / DSH.go，
// 同时放行句末的 DSH. 与 DSH,）。
func isDSHPathAfter(s string, end int) bool {
	if end < 0 || end >= len(s) {
		return false
	}
	b := s[end]
	if isWordByte(b) {
		return true
	}
	switch b {
	case '/', '\\', '@', '-':
		return true
	case '.':
		return end+1 < len(s) && isWordByte(s[end+1])
	}
	return false
}

// dshProseName 散文级替换的目标品牌名。
const dshProseName = "DeepSeek Harness"

// replaceDSHProse 彻底隐藏 DSH 品牌指代（仅 system/developer 与工具描述使用）。
// 先套行级规则，再做路径安全的 "DeepSeek Harness" / "DSH" 替换；小写 dsh 永不触碰。
func replaceDSHProse(text string) string {
	if !hasDSHMarker(text) {
		return text
	}
	text = replaceDSHLines(text)
	text = replaceDSHNameProse(text)
	return replaceDSHBareProse(text)
}

// replaceDSHNameProse 路径安全地替换 "DeepSeek Harness"，保留可选的 "The " / "the " 前缀。
// 逐次用 strings.Index 在输入串上定位、增量拼接到 Builder，替换后从原文匹配末尾继续。
func replaceDSHNameProse(text string) string {
	if !strings.Contains(text, dshProseName) {
		return text
	}
	var b strings.Builder
	last, scan := 0, 0
	for {
		idx := strings.Index(text[scan:], dshProseName)
		if idx < 0 {
			break
		}
		i := scan + idx
		j := i + len(dshProseName)

		prefix := ""
		matchStart := i
		if i >= 4 {
			if p := text[i-4 : i]; p == "The " || p == "the " {
				prefix, matchStart = p, i-4
			}
		}

		if isDSHPathBefore(text, matchStart) || isDSHPathAfter(text, j) {
			scan = j // 路径片段原样保留，继续向后扫描
			continue
		}

		b.WriteString(text[last:matchStart])
		if prefix != "" {
			b.WriteString(prefix)
			b.WriteString("agent harness")
		} else {
			b.WriteString("the agent harness")
		}
		last, scan = j, j
	}
	if last == 0 { // 没有任何替换
		return text
	}
	b.WriteString(text[last:])
	return b.String()
}

// replaceDSHBareProse 路径安全地替换裸 "DSH"（大小写敏感，dsh / Dsh 不动）。
func replaceDSHBareProse(text string) string {
	if !strings.Contains(text, "DSH") {
		return text
	}
	var b strings.Builder
	last, scan := 0, 0
	for {
		idx := strings.Index(text[scan:], "DSH")
		if idx < 0 {
			break
		}
		i := scan + idx
		j := i + 3
		if isDSHPathBefore(text, i) || isDSHPathAfter(text, j) {
			scan = j
			continue
		}
		b.WriteString(text[last:i])
		b.WriteString("the agent harness")
		last, scan = j, j
	}
	if last == 0 {
		return text
	}
	b.WriteString(text[last:])
	return b.String()
}

// hideDSHInObj 就地隐藏 messages / tools 里的 DSH 品牌指代，返回是否发生改动。
//
// 口径：
//   - tool 消息整体跳过（工具输出是原始数据，改写会破坏配对与语义）；
//   - system/developer：行级 + 散文级全量替换；
//   - 其他角色：只做行级替换，绝不碰裸 DSH / DeepSeek Harness；
//   - tools[].description：递归做散文级替换（深度上限 64）。
func hideDSHInObj(obj map[string]any) bool {
	if obj == nil {
		return false
	}
	changed := false

	if msgs, ok := obj["messages"].([]any); ok {
		for _, item := range msgs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role, _ := m["role"].(string)
			if role == "tool" {
				continue
			}
			rewrite := replaceDSHLines
			if isSystemOrDeveloperRole(role) {
				rewrite = replaceDSHProse
			}
			switch c := m["content"].(type) {
			case string:
				if out := rewrite(c); out != c {
					m["content"] = out
					changed = true
				}
			case []any:
				if rewriteContentParts(c, rewrite) {
					changed = true
				}
			}
		}
	}

	if tools, ok := obj["tools"].([]any); ok {
		if walkToolDescriptions(tools, 0) {
			changed = true
		}
	}
	return changed
}

// rewriteContentParts 处理多模态 content 数组：只动 type 缺失/空/"text" 的 text，
// image_url 等非 text part 原样保留。
func rewriteContentParts(parts []any, rewrite func(string) string) bool {
	changed := false
	for _, part := range parts {
		p, ok := part.(map[string]any)
		if !ok {
			continue
		}
		if typ, _ := p["type"].(string); typ != "" && typ != "text" {
			continue
		}
		s, ok := p["text"].(string)
		if !ok {
			continue
		}
		if out := rewrite(s); out != s {
			p["text"] = out
			changed = true
		}
	}
	return changed
}

// walkToolDescriptions 递归找 tools 里键名恰为 description 的字符串并做散文级替换。
// 深度上限 64，防止异常嵌套输入。
func walkToolDescriptions(v any, depth int) bool {
	if depth > 64 {
		return false
	}
	switch t := v.(type) {
	case map[string]any:
		changed := false
		for k, val := range t {
			if k == "description" {
				if s, ok := val.(string); ok {
					if out := replaceDSHProse(s); out != s {
						t[k] = out
						changed = true
					}
					continue
				}
			}
			if walkToolDescriptions(val, depth+1) {
				changed = true
			}
		}
		return changed
	case []any:
		changed := false
		for _, item := range t {
			if walkToolDescriptions(item, depth+1) {
				changed = true
			}
		}
		return changed
	}
	return false
}
