// tool_schema.go tools[].function.parameters JSON Schema 深度清洗。
//
// 上游对工具定义做严格 JSON Schema 文法校验（400 code=11129 invalid_function_call_
// parameters），比主流实现（V8 strict / RE2 / AJV 默认档）更严。实案与移植来源
// （Magpie 侧 schema 清洗管线）确认四类形态会整体拒收：
//
//	A. 正则 pattern 非标转义：`\_`（字面下划线）与裸 `\0`（NUL，非八进制转义）；
//	   另有一条 UTF-16 代理区「全匹配排除」正则（^[^\uD800-\uDFFF]*$）上游不认，
//	   直接删除。
//	B. tuple 形式的 items 数组（draft-04/旧 AJV 产物）：改为 anyOf，并删 additionalItems。
//	C. 基础形态：type 大小写/重复/非法值、required 非字符串项、空 enum。
//	D. 参数根对象是 allOf/anyOf/oneOf 组合（常见于 $ref 展平后的 MCP 工具定义）：
//	   上游只认根级 type=object + properties，需展平并合并 required。
//
// 与 normalizeToolPatterns 的边界一致：只动 tools 子树里的 parameters，绝不碰
// messages 正文；独立于 sanitize 开关（这是「让请求通过」，不是脱敏）。
// 所有递归均带深度上限，防恶意深嵌套 schema 栈溢出。
package upstream

import (
	"encoding/json"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

const (
	// maxSchemaDepth 规则 A/B/C 通用递归深度上限。
	maxSchemaDepth = 64
	// maxSchemaRootDepth 规则 D 根对象展平的递归深度上限（分支再组合再展平）。
	maxSchemaRootDepth = 8
	// maxRefChain $ref 本地指针链式解析的跳数上限（防 A→B→A 之外的长链）。
	maxRefChain = 32
)

// validSchemaTypes JSON Schema 合法 type 集（上游只认这 7 种小写形态）。
var validSchemaTypes = map[string]struct{}{
	"string":  {},
	"number":  {},
	"integer": {},
	"boolean": {},
	"object":  {},
	"array":   {},
	"null":    {},
}

// schemaSingleKeys 值为单个 schema 的关键字（additionalProperties 为 bool 时保持不动）。
var schemaSingleKeys = []string{
	"items", "additionalProperties", "not", "if", "then", "else", "contains", "propertyNames",
}

// schemaArrayKeys 值为 schema 数组的关键字。
var schemaArrayKeys = []string{"anyOf", "oneOf", "allOf", "prefixItems"}

// schemaMapKeys 值为「名字 → schema」映射的关键字。注意这些映射的键是**用户数据**
// （属性名），绝不能被当成 schema 关键字改写，只递归其值。
// dependencies 是 draft-04 的依赖声明：值是 schema（map）或属性名数组；
// 后者在 eachSubSchema 里因元素不是 map 自然跳过，前者照常递归清洗。
var schemaMapKeys = []string{"properties", "$defs", "definitions", "patternProperties", "dependentSchemas", "dependencies"}

// normalizeToolSchemas 统一入口：清洗 obj["tools"] 中每项的 function.parameters 与
// 裸 parameters。无 tools / 非对象 parameters → 零改动。
func normalizeToolSchemas(obj map[string]any) {
	rawTools, ok := obj["tools"].([]any)
	if !ok {
		return
	}
	for _, raw := range rawTools {
		tool, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		// OpenAI 形态 tools[].function.parameters；裸 tools[].parameters 兼容。
		if fn, ok := tool["function"].(map[string]any); ok {
			normalizeToolParameters(fn["parameters"])
		}
		normalizeToolParameters(tool["parameters"])
	}
}

// normalizeToolParameters 对单个 tool 的参数根 schema 依次执行：
// 根对象展平（D）→ 正则修复（A）+ tuple items（B）→ 基础形态清洗（C）。
// 顺序不可换：$ref / allOf / anyOf / oneOf 合并进根 properties 的子 schema 可能来自
// 任意容器（如 #/x-defs/A），必须先展平再清洗，否则会漏跑规则 A/B/C（QA-A2 P2-2）。
func normalizeToolParameters(v any) {
	ps, ok := v.(map[string]any)
	if !ok || ps == nil {
		return
	}
	normalizeObjectRoot(ps, ps, 0)
	fixSchemaPatterns(ps, 0)
	fitSchemaShape(ps, 0)
}

// eachSubSchema 只按已知 schema 关键字遍历直接子 schema，避免把 properties 等
// 映射里的属性名误当关键字（例如用户定义了一个名为 "items" 的参数）。
//
// 数组元素类型同时兼容 `[]any`（JSON 反序列化产物）与 `[]map[string]any`
// （本包规则 B 内部构造产物），后者是防御性兜底，避免任何一处漏转类型导致
// 分支子树被整体跳过、不再参与后续清洗。
func eachSubSchema(s map[string]any, fn func(map[string]any)) {
	visit := func(v any) {
		switch list := v.(type) {
		case map[string]any:
			fn(list)
		case []any:
			for _, e := range list {
				switch m := e.(type) {
				case map[string]any:
					fn(m)
				case []map[string]any:
					for _, sm := range m {
						fn(sm)
					}
				}
			}
		case []map[string]any:
			for _, m := range list {
				fn(m)
			}
		}
	}
	for _, k := range schemaSingleKeys {
		visit(s[k])
	}
	for _, k := range schemaArrayKeys {
		visit(s[k])
	}
	for _, k := range schemaMapKeys {
		if m, ok := s[k].(map[string]any); ok {
			for _, v := range m {
				visit(v)
			}
		}
	}
}

// schemaMapList 把 schema 数组统一转换为「[]any 装载的 map 元素列表」：
// 兼容 JSON 反序列化的 []any 与本包内部可能构造的 []map[string]any。
// ok=false 表示不是数组；ok=true 但空列表表示数组里没有对象元素。
//
// 统一用 []any 输出是硬约束：后续 eachSubSchema / JSON 往返都按 []any 判定，
// 若构造 [](map[string]any) 会因类型断言失败被整段跳过（QA-A 缺陷 1）。
func schemaMapList(v any) ([]any, bool) {
	switch list := v.(type) {
	case []any:
		out := make([]any, 0, len(list))
		for _, e := range list {
			if m, ok := e.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out, true
	case []map[string]any:
		out := make([]any, 0, len(list))
		for _, m := range list {
			out = append(out, m)
		}
		return out, true
	default:
		return nil, false
	}
}

// ---------------------------------------------------------------------------
// 规则 A：正则 pattern 修复 + 规则 B：tuple items 归一化
// ---------------------------------------------------------------------------

// fixSchemaPatterns 递归修复 schema 树里的 pattern 值 / patternProperties 键，
// 并把 tuple 形式的 items 数组归一化为 anyOf（同遍历完成规则 B）。
// depth 上限 maxSchemaDepth，防深嵌套栈溢出。
func fixSchemaPatterns(node any, depth int) {
	if depth > maxSchemaDepth {
		return
	}
	s, ok := node.(map[string]any)
	if !ok {
		return
	}
	// 规则 A-1：pattern 值：`\_` → `_`，再修非八进制 \0。
	if p, ok := s["pattern"].(string); ok {
		p = normalizePatternEscapes(p)
		if isSurrogateGuardPattern(p) {
			// 上游不认 UTF-16 代理区排除正则（且该 pattern 由框架自动生成，
			// 删除后语义放宽为「任意串」，对工具入参校验无实际影响）。
			delete(s, "pattern")
		} else {
			s["pattern"] = p
		}
	}
	// 规则 A-2：patternProperties 键也是正则（map 键不可原地改，命中时重建该层）。
	// 原键排序后重建：归一化可能把两个不同键折叠成同一键（如 `^a\_b$` 与 `^a_b$`），
	// map 迭代无序会让「谁覆盖谁」随机化 → 这里排序 + 冲突时合并 allOf，结果确定。
	if pp, ok := s["patternProperties"].(map[string]any); ok {
		keys := make([]string, 0, len(pp))
		for k := range pp {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fixed := make(map[string]any, len(pp))
		rebuilt := false
		for _, k := range keys {
			v := pp[k]
			nk := normalizePatternEscapes(k)
			if nk != k {
				rebuilt = true
			}
			prev, exists := fixed[nk]
			if !exists {
				fixed[nk] = v
				continue
			}
			if jsonSignature(prev) == jsonSignature(v) {
				continue // 同定义，折叠即可
			}
			fixed[nk] = mergeAllOfSchemas(prev, v)
		}
		if rebuilt {
			s["patternProperties"] = fixed
		}
	}
	// 规则 B：tuple 形式 items（数组）→ 单个 schema / anyOf，并删 additionalItems。
	// anyOf 列表必须是 []any（JSON 反序列化同构），否则 eachSubSchema/JSON 往返
	// 会因类型断言失败整段跳过（QA-A 缺陷 1）。
	if list, ok := schemaMapList(s["items"]); ok {
		switch len(list) {
		case 0:
			s["items"] = map[string]any{}
		case 1:
			s["items"] = list[0]
		default:
			s["items"] = map[string]any{"anyOf": list}
		}
		delete(s, "additionalItems")
	}
	eachSubSchema(s, func(sub map[string]any) { fixSchemaPatterns(sub, depth+1) })
}

// normalizePatternEscapes pattern / patternProperties 键的统一转义修复管线：
// 先做转义感知的 `\_` → `_`，再修非八进制 `\0` → `\u0000`。
func normalizePatternEscapes(s string) string {
	return replaceNulEscape(unescapeUnderscoreEscape(s))
}

// unescapeUnderscoreEscape 把正则里「转义的字面下划线」`\_` 去转义为 `_`。
//
// 必须从左到右做转义感知扫描，不能盲目 ReplaceAll（QA-A 缺陷 2）：
//   - `\\`（转义反斜杠）保留 2 字符并步进 2；
//   - 仅当 `\` 紧跟 `_`（即该 `_` 前是奇数个反斜杠里的最后一个）时输出 `_`；
//   - `\\_`（字面反斜杠 + 下划线）原样保留，绝不能被误改成非法转义 `\_`。
func unescapeUnderscoreEscape(s string) string {
	if !strings.Contains(s, `\_`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			i++
			continue
		}
		if i+1 >= len(s) {
			b.WriteByte(s[i])
			break
		}
		switch next := s[i+1]; next {
		case '\\':
			b.WriteByte('\\')
			b.WriteByte('\\')
			i += 2
		case '_':
			b.WriteByte('_')
			i += 2
		default:
			b.WriteByte('\\')
			b.WriteByte(next)
			i += 2
		}
	}
	return b.String()
}

// mergeAllOfSchemas 合并两个归一化后撞键的 patternProperties 定义：
// 保留两个等价正则的共同约束（allOf 语义）。若已有值本身是 allOf，直接追加分支。
func mergeAllOfSchemas(prev, cur any) map[string]any {
	if pm, ok := prev.(map[string]any); ok {
		if arr, ok := pm["allOf"].([]any); ok {
			merged := make([]any, 0, len(arr)+1)
			merged = append(merged, arr...)
			merged = append(merged, cur)
			out := make(map[string]any, len(pm)+1)
			for k, v := range pm {
				out[k] = v
			}
			out["allOf"] = merged
			return out
		}
	}
	return map[string]any{"allOf": []any{prev, cur}}
}

// sameSchemaMap 判断两个 schema map 是否为同一对象（map 不能直接用 == 比较）。
// 用于识别「根 $ref 指向自己」的自引用回退场景。
func sameSchemaMap(a, b map[string]any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

// replaceNulEscape 把正则里的非八进制 `\0` 转义改写为 `\u0000`（JSON/上游校验器
// 不认 `\0`；`\u0000` 是同一语义的合法写法）。
//
// 扫描规则从左到右：
//   - `\\`（转义反斜杠）保留 2 字符并跳过；
//   - `\0` 且后一位不是 0-9 → 输出 `\u0000`；
//   - `\01` 等八进制转义（后一位是数字）保留原样；
//   - 其它 `\x` 两字符原样保留（`\d`、`\w` 等常用转义不动）。
func replaceNulEscape(s string) string {
	if !strings.Contains(s, `\0`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			i++
			continue
		}
		if i+1 >= len(s) {
			b.WriteByte(s[i])
			break
		}
		next := s[i+1]
		switch {
		case next == '\\':
			b.WriteByte('\\')
			b.WriteByte('\\')
			i += 2
		case next == '0':
			if i+2 < len(s) && s[i+2] >= '0' && s[i+2] <= '9' {
				// 八进制转义（\01 / \012）原样保留。
				b.WriteByte('\\')
				b.WriteByte('0')
			} else {
				b.WriteString(`\u0000`)
			}
			i += 2
		default:
			b.WriteByte('\\')
			b.WriteByte(next)
			i += 2
		}
	}
	return b.String()
}

// isSurrogateGuardPattern 判断是否为「排除 UTF-16 代理区」的全匹配正则。
// JSON 里写成 "^[^\\uD800-\\uDFFF]*$" 时反序列化到 Go string 是字面反斜杠+u 的
// "^[^\uD800-\uDFFF]*$"；同时兼容带转义方括号的写法（^\[...\]*$）。
func isSurrogateGuardPattern(p string) bool {
	return p == `^[^\uD800-\uDFFF]*$` || p == `^\[^\uD800-\uDFFF\]*$`
}

// ---------------------------------------------------------------------------
// 规则 C：基础 Schema 形态清洗
// ---------------------------------------------------------------------------

// fitSchemaShape 递归清洗基础形态：type / required / enum，并下钻子 schema。
// 只按关键字语义处理（eachSubSchema），properties 等映射里的属性名不受影响。
func fitSchemaShape(s map[string]any, depth int) {
	if depth > maxSchemaDepth {
		return
	}
	normalizeSchemaType(s)
	normalizeSchemaRequired(s)
	// enum：非数组或空数组 → 删除；非空枚举按 JSON 签名保序去重
	// （enum 与 required 一样受 uniqueItems:true 约束，重复项会被 11129 拒收）。
	if e, ok := s["enum"]; ok {
		if arr, ok := e.([]any); !ok || len(arr) == 0 {
			delete(s, "enum")
		} else {
			uniq := make([]any, 0, len(arr))
			seen := make(map[string]bool, len(arr))
			for _, item := range arr {
				sig := jsonSignature(item)
				if seen[sig] {
					continue
				}
				seen[sig] = true
				uniq = append(uniq, item)
			}
			if len(uniq) != len(arr) {
				s["enum"] = uniq
			}
		}
	}
	eachSubSchema(s, func(sub map[string]any) { fitSchemaShape(sub, depth+1) })
}

// normalizeSchemaType type 只保留合法小写形态并保序去重：
// 0 个 → 删除；1 个 → 字符串；≥2 个 → 数组。非 string/[]any → 删除。
func normalizeSchemaType(s map[string]any) {
	raw, ok := s["type"]
	if !ok {
		return
	}
	switch v := raw.(type) {
	case string:
		t := strings.ToLower(strings.TrimSpace(v))
		if _, ok := validSchemaTypes[t]; ok {
			s["type"] = t
			return
		}
		delete(s, "type")
	case []any:
		uniq := make([]any, 0, len(v))
		seen := make(map[string]bool, len(v))
		for _, e := range v {
			str, ok := e.(string)
			if !ok {
				continue
			}
			t := strings.ToLower(strings.TrimSpace(str))
			if _, ok := validSchemaTypes[t]; !ok || seen[t] {
				continue
			}
			seen[t] = true
			uniq = append(uniq, t)
		}
		switch len(uniq) {
		case 0:
			delete(s, "type")
		case 1:
			s["type"] = uniq[0]
		default:
			s["type"] = uniq
		}
	default:
		delete(s, "type")
	}
}

// normalizeSchemaRequired required 必须是非空字符串数组形态：非 []any → 删除；
// []any 中仅保留 string 元素（原本全合法时不改动）。
// normalizeSchemaRequired required 必须是「非空、无重复的字符串数组」：
// 非 []any → 删除；[]any 中仅保留 string 元素并保序去重；去重/过滤后为空 → 删除。
//
// 两个上游硬约束（严格校验器按 11129 拒收）：
//   - draft-04/06/07 的 required 要求 minItems:1 → `required: []` 不能残留；
//   - required 是 uniqueItems:true → `["a","a"]`（根 $ref/allOf 合并撞车常见）
//     不能残留重复项。
func normalizeSchemaRequired(s map[string]any) {
	raw, ok := s["required"]
	if !ok {
		return
	}
	arr, ok := raw.([]any)
	if !ok {
		delete(s, "required")
		return
	}
	kept := make([]any, 0, len(arr))
	seen := make(map[string]bool, len(arr))
	for _, e := range arr {
		str, ok := e.(string)
		if !ok || seen[str] {
			continue
		}
		seen[str] = true
		kept = append(kept, str)
	}
	if len(kept) == 0 {
		delete(s, "required")
		return
	}
	s["required"] = kept
}

// ---------------------------------------------------------------------------
// 规则 D：参数根对象展平（allOf / anyOf / oneOf → type=object + properties）
// ---------------------------------------------------------------------------

// maxFlattenSteps 单次 normalizeObjectRoot 调用的全局展平预算（分支访问次数上限）。
// 防「非 $ref 的畸形深层组合」按路径展开造成指数级工作量：即使 memo 未命中，
// 总分支访问次数也绝不越过该上限——宁可少展平，也不能被一个小请求拖垮。
const maxFlattenSteps = 512

// maxFlattenWork 单次 normalizeObjectRoot 调用的属性/required 元素级工作量上限。
// 分支预算（maxFlattenSteps）只按分支数计，挡不住「512 个别名指向同一个 2 万属性
// 目标」这类「分支少、单分支巨大」的放大；这里按每个被合并的 property / required
// 元素 / jsonSignature 调用扣 1 点工作量，超限即受控停止。
//
// 取值依据：正常巨型工具（100 props × 512 互异分支 ≈ 5 万）可能触顶，但真实场景
// 远小于此；而恶意 512 × 20000 = 1e7 的放大在 32768 点后立刻停止，耗时可控。
const maxFlattenWork = 32768

// flattenCtx 单次 normalizeObjectRoot 调用的共享上下文。
//   - memo 按本地 $ref 字符串记忆化「已展平分支」；
//   - memoByPtr 按**解析完成后最终目标对象指针**记忆化：A0..An 等互异别名指向同一
//     目标时共享同一次展平结果（QA-A5 别名扇出 DoS 的根本封堵点）；
//   - root 为本地 $ref 的解析根（parameters 自身），$defs 原对象不被就地改写；
//   - steps 限制分支访问次数，work 限制属性/required 元素级总工作量。
type flattenCtx struct {
	root      map[string]any
	memo      map[string]map[string]any
	memoByPtr map[uintptr]map[string]any
	steps     int
	work      int
}

// take 申请一步展平预算；耗尽返回 false，调用方退化为「该分支不展平」。
func (c *flattenCtx) take() bool {
	if c.steps >= maxFlattenSteps {
		return false
	}
	c.steps++
	return true
}

// takeWork 申请 n 点元素级预算（property 键 / required 元素 / jsonSignature 调用）；
// 耗尽返回 false，调用方立即停止当前合并循环并收尾。
func (c *flattenCtx) takeWork(n int) bool {
	if n <= 0 {
		return true
	}
	if c.work+n > maxFlattenWork {
		return false
	}
	c.work += n
	return true
}

// normalizeObjectRoot 把参数根 schema 的多形态组合展平为单一 object：
//   - 根自身是 $ref（如 zod-to-json-schema $refStrategy:"root"）→ 先解析并合并目标；
//   - allOf 分支（解析 $ref 后）：properties 合并（已有键不覆盖）、required 追加；
//   - anyOf / oneOf 的对象分支：properties 跨分支去重合并（同名不同定义 → anyOf），
//     required 只保留所有对象分支的交集；
//   - 最后删除根级 allOf/anyOf/oneOf（及已消解的根 $ref），置 type=object +
//     properties，required 保序去重且只保留 props 中存在的键。
//
// 所有分支解析/展平共享同一个 flattenCtx（memo + 预算），K 叉 $ref DAG 只按
// 「不同引用」线性展开，而不是按路径指数展开（QA-A2 P1 DoS）。
func normalizeObjectRoot(ps map[string]any, root map[string]any, depth int) {
	if ps == nil || root == nil || depth > maxSchemaRootDepth {
		return
	}
	ctx := &flattenCtx{
		root:      root,
		memo:      map[string]map[string]any{},
		memoByPtr: map[uintptr]map[string]any{},
	}
	ctx.absorbRootRef(ps)
	ctx.flatten(ps, depth)
}

// absorbRootRef 处理「parameters 自身就是 $ref」的形态：
// 解析目标后把 properties / required / allOf / anyOf / oneOf（以及根无 type 时的
// type）合并到当前根，并删除根的 $ref；$defs / definitions 原样保留供内部引用。
// 悬空 / 自引用 / 循环 → 安全回退（不删除、不 panic）。
func (c *flattenCtx) absorbRootRef(ps map[string]any) {
	ref, ok := ps["$ref"].(string)
	if !ok {
		return
	}
	ref = strings.TrimSpace(ref)
	if !strings.HasPrefix(ref, "#/") {
		return
	}
	tgt := resolveLocalRef(c.root, ps, map[string]bool{})
	if tgt == nil || sameSchemaMap(tgt, ps) {
		return
	}
	delete(ps, "$ref")
	if _, has := ps["type"]; !has {
		if t, ok := tgt["type"]; ok {
			ps["type"] = t
		}
	}
	if tp, ok := tgt["properties"].(map[string]any); ok && len(tp) > 0 {
		cur, ok := ps["properties"].(map[string]any)
		if !ok {
			cur = map[string]any{}
			ps["properties"] = cur
		}
		for k, v := range tp {
			if _, exists := cur[k]; !exists {
				cur[k] = v
			}
		}
	}
	if tr, ok := tgt["required"].([]any); ok && len(tr) > 0 {
		cur, _ := ps["required"].([]any)
		merged := make([]any, 0, len(cur)+len(tr))
		merged = append(merged, cur...)
		merged = append(merged, tr...)
		ps["required"] = merged
	}
	for _, key := range []string{"allOf", "anyOf", "oneOf"} {
		src, ok := schemaMapList(tgt[key])
		if !ok || len(src) == 0 {
			continue
		}
		cur, _ := schemaMapList(ps[key])
		merged := make([]any, 0, len(cur)+len(src))
		merged = append(merged, cur...)
		merged = append(merged, src...)
		ps[key] = merged
	}
}

// flatten 展平单个 schema 节点的根级组合，结果原地写回 ps。
func (c *flattenCtx) flatten(ps map[string]any, depth int) {
	if ps == nil || depth > maxSchemaRootDepth {
		return
	}
	// 分支长度判断不做整表拷贝（大列表下 schemaMapList 会 O(n) 分配）。
	hasBranch := func(key string) bool {
		switch list := ps[key].(type) {
		case []any:
			return len(list) > 0
		case []map[string]any:
			return len(list) > 0
		}
		return false
	}
	// 快速路径：已是纯 object（无组合关键字）→ 不动。
	if t, _ := ps["type"].(string); strings.EqualFold(strings.TrimSpace(t), "object") &&
		!hasBranch("allOf") && !hasBranch("anyOf") && !hasBranch("oneOf") {
		return
	}

	props := map[string]any{}
	if existing, ok := ps["properties"].(map[string]any); ok {
		for k, v := range existing {
			props[k] = v
		}
	}
	var required []any
	if r, ok := ps["required"].([]any); ok {
		required = append(required, r...)
	}

	// allOf：逐分支解析 $ref（memo 命中则复用），properties 合并、required 追加。
	// 三层防护：列表内 branchKey 去重 → 解析后目标对象指针去重（互异别名同目标）
	// → 分支预算 + 元素级工作量预算（超限受控停止）。
	workDone := false
	if arr, ok := schemaMapList(ps["allOf"]); ok {
		seen := make(map[string]bool, len(arr))
		seenTarget := make(map[uintptr]struct{}, len(arr))
		for _, raw := range arr {
			b, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			key := branchKey(b)
			if seen[key] {
				continue
			}
			seen[key] = true
			if !c.take() {
				break
			}
			rb := c.branch(b, depth)
			tp := reflect.ValueOf(rb).Pointer()
			if _, dup := seenTarget[tp]; dup {
				continue // 互异别名指向同一目标 → 只合并一次
			}
			seenTarget[tp] = struct{}{}
			if bp, ok := rb["properties"].(map[string]any); ok {
				for k, v := range bp {
					if _, exists := props[k]; exists {
						continue
					}
					if !c.takeWork(1) {
						workDone = true
						break
					}
					props[k] = v
				}
			}
			if workDone {
				break
			}
			if br, ok := rb["required"].([]any); ok {
				for _, r := range br {
					if !c.takeWork(1) {
						workDone = true
						break
					}
					required = append(required, r)
				}
			}
			if workDone {
				break
			}
		}
	}

	// anyOf / oneOf：收集对象分支（type=object 或带 properties）。
	var branches []map[string]any
	var mergedKeys []string
	variants := map[string][]any{} // 属性名 → 跨分支去重后的定义列表
	variantSeen := map[string]map[string]bool{}
	seenBranch := map[string]bool{}
	seenTarget := map[uintptr]struct{}{}
branchLoop:
	for _, key := range []string{"anyOf", "oneOf"} {
		if workDone {
			break
		}
		arr, ok := schemaMapList(ps[key])
		if !ok {
			continue
		}
		for _, raw := range arr {
			b, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			bk := branchKey(b)
			if seenBranch[bk] {
				continue // 同一 $ref / 同一对象分支在同一列表里只处理一次
			}
			seenBranch[bk] = true
			if !c.take() {
				break branchLoop // 分支预算耗尽：受控停止
			}
			rb := c.branch(b, depth)
			tp := reflect.ValueOf(rb).Pointer()
			if _, dup := seenTarget[tp]; dup {
				continue // 互异别名指向同一目标 → 只合并一次（QA-A5 F1）
			}
			seenTarget[tp] = struct{}{}
			if !isObjectSchema(rb) {
				continue
			}
			branches = append(branches, rb)
			bp, ok := rb["properties"].(map[string]any)
			if !ok {
				continue
			}
			// 排序保证合并结果确定（map 迭代无序会让 anyOf 列表顺序抖动）。
			keys := make([]string, 0, len(bp))
			for k := range bp {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if _, exists := props[k]; exists {
					continue
				}
				if !c.takeWork(1) {
					workDone = true
					break
				}
				list, recorded := variants[k]
				if !recorded {
					// 首个定义：只记录值。签名（json.Marshal）延迟到出现第二个
					// 定义时才补算——单分支巨型 schema（含 512 别名指向同一目标
					// 去重后的 1 个分支）因此完全不产生序列化开销。
					mergedKeys = append(mergedKeys, k)
					variants[k] = append(list, bp[k])
					continue
				}
				sigs, ok := variantSeen[k]
				if !ok {
					sigs = make(map[string]bool, len(list)+1)
					for _, prev := range list {
						sigs[jsonSignature(prev)] = true
					}
					variantSeen[k] = sigs
				}
				sig := jsonSignature(bp[k])
				if sigs[sig] {
					continue
				}
				sigs[sig] = true
				variants[k] = append(list, bp[k])
			}
			if workDone {
				break branchLoop
			}
		}
	}
	for _, k := range mergedKeys {
		if _, exists := props[k]; exists {
			continue
		}
		list := variants[k]
		switch len(list) {
		case 0:
			continue
		case 1:
			props[k] = list[0]
		default:
			props[k] = map[string]any{"anyOf": list}
		}
	}
	// 所有对象分支共同 required 的键（交集）才追加到根 required。
	// 每个分支的 required 先转成 map 查表，交集判断 O(R) 而非 O(R × B)；
	// 建表与追加均扣元素级工作量预算。
	if len(branches) > 0 && !workDone {
		sets := make([]map[string]struct{}, 0, len(branches)-1)
		for _, b := range branches[1:] {
			set := make(map[string]struct{})
			for _, k := range orderedStrings(b["required"]) {
				if !c.takeWork(1) {
					workDone = true
					break
				}
				set[k] = struct{}{}
			}
			if workDone {
				break
			}
			sets = append(sets, set)
		}
		if !workDone {
			for _, k := range orderedStrings(branches[0]["required"]) {
				common := true
				for _, set := range sets {
					if _, ok := set[k]; !ok {
						common = false
						break
					}
				}
				if !common {
					continue
				}
				if !c.takeWork(1) {
					break
				}
				required = append(required, k)
			}
		}
	}

	delete(ps, "allOf")
	delete(ps, "anyOf")
	delete(ps, "oneOf")
	ps["type"] = "object"
	ps["properties"] = props
	// required：保序去重，且只保留 props 中存在的键（合并后可能已被丢弃）。
	out := make([]any, 0, len(required))
	seen := map[string]bool{}
	for _, r := range required {
		str, ok := r.(string)
		if !ok || seen[str] {
			continue
		}
		if _, exists := props[str]; !exists {
			continue
		}
		seen[str] = true
		out = append(out, str)
	}
	if len(out) == 0 {
		delete(ps, "required")
	} else {
		ps["required"] = out
	}
}

// branchKey 生成「同一组合列表内」的分支去重键：
//   - 本地 $ref（#/... 或 #）→ "ref:" + 规范化指针（同一引用只处理一次）；
//   - 内联对象 → "ptr:" + 对象地址（同一 map 实例只处理一次）。
//
// 目的：`anyOf: [{"$ref": A} × 20000]` 这类同引用扇出在进入 jsonSignature /
// properties 合并 / required 交集之前就被折叠为 1 个分支（QA-A4 F1 DoS）。
func branchKey(b map[string]any) string {
	if ref, ok := b["$ref"].(string); ok {
		ref = strings.TrimSpace(ref)
		if strings.HasPrefix(ref, "#") {
			return "ref:" + ref
		}
	}
	return "ptr:" + strconv.FormatUint(uint64(reflect.ValueOf(b).Pointer()), 10)
}

// branch 解析并（必要时）展平一个组合分支，返回可安全只读的 schema：
//   - 本地 $ref 先查 memo（按引用串），命中直接复用展平结果；
//   - 解析后按**最终目标对象指针**再查 memoByPtr：互异别名指向同一目标时只展平一次；
//   - 未命中才深拷贝副本递归展平（绝不改 root/$defs 里的原对象），结果回填两级 memo；
//   - 非 $ref / 悬空 / 循环 / 预算耗尽 → 原样返回。
func (c *flattenCtx) branch(b map[string]any, depth int) map[string]any {
	if b == nil {
		return b
	}
	ref, hasRef := b["$ref"].(string)
	if hasRef {
		ref = strings.TrimSpace(ref)
		hasRef = strings.HasPrefix(ref, "#")
	}
	if hasRef {
		if cached, ok := c.memo[ref]; ok {
			return cached
		}
	}
	rb := resolveLocalRef(c.root, b, map[string]bool{})
	if rb == nil {
		return b
	}
	// 第二道记忆化：按解析后最终目标对象指针。A0..An 不同别名 → 同一 target ptr
	// → 只做一次深拷贝 + 递归展平，其余别名全部命中此处（QA-A5 F1）。
	ptr := reflect.ValueOf(rb).Pointer()
	if cached, ok := c.memoByPtr[ptr]; ok {
		if hasRef {
			c.memo[ref] = cached
		}
		return cached
	}
	if hasBranchKeyword(rb) && depth < maxSchemaRootDepth && c.take() {
		cp := deepCopySchema(rb).(map[string]any)
		c.flatten(cp, depth+1)
		rb = cp
	}
	c.memoByPtr[ptr] = rb
	if hasRef {
		c.memo[ref] = rb
	}
	return rb
}

// resolveLocalRef 解析 schema 里的本地 $ref（#/... JSON Pointer，支持 ~1→/、~0→~），
// 沿引用链跳转到目标 schema。visited 防循环；找不到 / 非本地 / 循环 / 链过长时
// 回退返回原 s（分支退化为无 properties 的普通 schema，不会误合并）。
func resolveLocalRef(root map[string]any, s map[string]any, visited map[string]bool) map[string]any {
	if s == nil {
		return s
	}
	cur := s
	for i := 0; i < maxRefChain; i++ {
		ref, ok := cur["$ref"].(string)
		if !ok {
			return cur
		}
		ref = strings.TrimSpace(ref)
		if !strings.HasPrefix(ref, "#") {
			return s // 远程/非本地引用不解析
		}
		if visited[ref] {
			return s // 循环引用
		}
		visited[ref] = true
		tgt := lookupLocalPointer(root, ref)
		if tgt == nil {
			return s // 指针悬空
		}
		cur = tgt
	}
	return s
}

// lookupLocalPointer 按 RFC 6901 本地指针取值（只返回对象节点）。
func lookupLocalPointer(root map[string]any, ref string) map[string]any {
	ptr := strings.TrimPrefix(ref, "#")
	if ptr == "" {
		return root
	}
	ptr = strings.TrimPrefix(ptr, "/")
	var cur any = root
	for _, tok := range strings.Split(ptr, "/") {
		tok = strings.ReplaceAll(tok, "~1", "/")
		tok = strings.ReplaceAll(tok, "~0", "~")
		switch c := cur.(type) {
		case map[string]any:
			nv, ok := c[tok]
			if !ok {
				return nil
			}
			cur = nv
		case []any:
			idx, err := strconv.Atoi(tok)
			if err != nil || idx < 0 || idx >= len(c) {
				return nil
			}
			cur = c[idx]
		default:
			return nil
		}
	}
	m, _ := cur.(map[string]any)
	return m
}

// hasBranchKeyword 分支自身是否仍含组合关键字（非空数组形式，数组类型双兼容）。
func hasBranchKeyword(s map[string]any) bool {
	for _, key := range []string{"allOf", "anyOf", "oneOf"} {
		if list, ok := schemaMapList(s[key]); ok && len(list) > 0 {
			return true
		}
	}
	return false
}

// isObjectSchema 判定分支是否是对象形态（type=object 或带 properties 映射）。
func isObjectSchema(s map[string]any) bool {
	if t, _ := s["type"].(string); strings.EqualFold(strings.TrimSpace(t), "object") {
		return true
	}
	_, ok := s["properties"].(map[string]any)
	return ok
}

// orderedStrings 取 required 数组里的字符串元素（保序）。
func orderedStrings(v any) []string {
	switch arr := v.(type) {
	case []string:
		return arr
	case []any:
		out := make([]string, 0, len(arr))
		for _, e := range arr {
			if str, ok := e.(string); ok {
				out = append(out, str)
			}
		}
		return out
	default:
		return nil
	}
}

// containsString 判断 required 数组是否包含某字符串。
func containsString(v any, want string) bool {
	for _, s := range orderedStrings(v) {
		if s == want {
			return true
		}
	}
	return false
}

// jsonSignature 以 JSON 序列化作为 schema 定义的等价签名（跨分支去重用）。
func jsonSignature(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(raw)
}

// deepCopySchema 深拷贝 schema 子树（map/[]any 递归），避免递归展平时改到 root 引用。
func deepCopySchema(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, val := range x {
			m[k] = deepCopySchema(val)
		}
		return m
	case []any:
		l := make([]any, len(x))
		for i, val := range x {
			l[i] = deepCopySchema(val)
		}
		return l
	default:
		return x
	}
}
