package upstream

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// 本文件独立覆盖 P0-2：tools[].function.parameters 的 JSON Schema 深度清洗
// （tool_schema.go 规则 A/B/C/D）。所有 body 都用 Go map 构造后 json.Marshal，
// 避免手写 JSON 的多层转义歧义（尤其是 `\_` / `\0` / `\uD800` 这类反斜杠序列）。
//
// 契约边界：
//   - 只动 tools 子树 parameters，messages 正文一字不动；
//   - 独立于 sanitize 开关；
//   - properties/$defs/definitions/patternProperties/dependentSchemas 下的
//     **属性名**是用户数据，不得当 schema 关键字改写。

// qaToolParamsBody 构造带单个工具的最小 chat body，返回准备后的 parameters 对象。
func qaToolParamsBody(t *testing.T, params any, sanitize bool) map[string]any {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"model":    "deepseek-v4.1-flash",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		"tools": []any{
			map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":       "t",
					"parameters": params,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	out := PrepareBodyOptWithEfforts(body, sanitize, nil)
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("unmarshal out: %v (out=%s)", err, out)
	}
	tools, ok := m["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("tools 结构破坏: %#v (out=%s)", m["tools"], out)
	}
	tool, ok := tools[0].(map[string]any)
	if !ok {
		t.Fatalf("tools[0] 非对象: %#v", tools[0])
	}
	fn, ok := tool["function"].(map[string]any)
	if !ok {
		t.Fatalf("tools[0].function 非对象: %#v", tool["function"])
	}
	ps, ok := fn["parameters"].(map[string]any)
	if !ok {
		t.Fatalf("parameters 非对象: %#v", fn["parameters"])
	}
	return ps
}

// qaPath 按路径取 schema 节点（string 为对象键，int 为数组下标）。
func qaPath(t *testing.T, root any, path ...any) any {
	t.Helper()
	cur := root
	for i, p := range path {
		switch k := p.(type) {
		case string:
			m, ok := cur.(map[string]any)
			if !ok {
				t.Fatalf("path %v 第 %d 段: 期望对象，got %T", path, i, cur)
			}
			v, exists := m[k]
			if !exists {
				t.Fatalf("path %v: 键 %q 不存在", path, k)
			}
			cur = v
		case int:
			arr, ok := cur.([]any)
			if !ok {
				t.Fatalf("path %v 第 %d 段: 期望数组，got %T", path, i, cur)
			}
			if k < 0 || k >= len(arr) {
				t.Fatalf("path %v: 下标 %d 越界（len=%d）", path, k, len(arr))
			}
			cur = arr[k]
		default:
			t.Fatalf("path %v: 非法路径段 %T", path, p)
		}
	}
	return cur
}

// qaProp 便捷取 properties.<name>。
func qaProp(t *testing.T, ps map[string]any, name string) map[string]any {
	t.Helper()
	props, ok := ps["properties"].(map[string]any)
	if !ok {
		t.Fatalf("properties 非对象: %#v", ps["properties"])
	}
	v, ok := props[name].(map[string]any)
	if !ok {
		t.Fatalf("properties.%s 非对象/缺失: %#v", name, props[name])
	}
	return v
}

func qaStr(t *testing.T, v any, ctx string) string {
	t.Helper()
	s, ok := v.(string)
	if !ok {
		t.Fatalf("%s 期望 string，got %T (%#v)", ctx, v, v)
	}
	return s
}

func qaMap(t *testing.T, v any, ctx string) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s 期望对象，got %T (%#v)", ctx, v, v)
	}
	return m
}

func qaArr(t *testing.T, v any, ctx string) []any {
	t.Helper()
	a, ok := v.([]any)
	if !ok {
		t.Fatalf("%s 期望数组，got %T (%#v)", ctx, v, v)
	}
	return a
}

// ---------------------------------------------------------------------------
// 规则 A：pattern / patternProperties / 代理区排除正则
// ---------------------------------------------------------------------------

func TestToolSchemaPatternEscapes(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		want     string
		wantGone bool // true 表示 pattern 键应被删除
	}{
		{"反斜杠下划线 → 下划线", `a\_b`, `a_b`, false},
		{"多个 \\_ 全部替换", `x\_y\_z`, `x_y_z`, false},
		{"裸 NUL 转义 → \\u0000", `\0`, `\u0000`, false},
		{"NUL 在字符类内", `[a\0b]`, `[a\u0000b]`, false},
		{"NUL 位于结尾", `abc\0`, `abc\u0000`, false},
		{"\\0\\0 连续两个", `\0\0`, `\u0000\u0000`, false},
		{"转义反斜杠 \\\\0 保留", `\\0`, `\\0`, false},
		{"八进制 \\01 保留", `\01`, `\01`, false},
		{"八进制 \\012 保留", `\012`, `\012`, false},
		{"常用正则转义不动", `^\d+\w*$`, `^\d+\w*$`, false},
		{"转义反斜杠后接下划线不动", `\\_`, `\\_`, false},
		{"组合：\\d + \\_ + \\0", `\d+\_\0`, `\d+_\u0000`, false},
		{"代理区排除全匹配 → 删除 pattern", `^[^\uD800-\uDFFF]*$`, "", true},
		{"代理区排除转义方括号 → 删除 pattern", `^\[^\uD800-\uDFFF\]*$`, "", true},
		{"代理区排除但量词不同 → 保留", `^[^\uD800-\uDFFF]+$`, `^[^\uD800-\uDFFF]+$`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			params := map[string]any{
				"type": "object",
				"properties": map[string]any{
					"v": map[string]any{"type": "string", "pattern": c.in},
				},
			}
			ps := qaToolParamsBody(t, params, false)
			v := qaProp(t, ps, "v")
			if c.wantGone {
				if _, exists := v["pattern"]; exists {
					t.Fatalf("pattern 应被删除，仍为 %q (params=%v)", v["pattern"], ps)
				}
				return
			}
			if got := qaStr(t, v["pattern"], "pattern"); got != c.want {
				t.Fatalf("pattern = %q want %q", got, c.want)
			}
		})
	}
}

func TestToolSchemaPatternProperties(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"nested": map[string]any{
				"type": "object",
				"patternProperties": map[string]any{
					`^x\_y$`: map[string]any{"type": "STRING", "pattern": `q\0r`},
				},
			},
		},
		"patternProperties": map[string]any{
			`^a\_b\_$`: map[string]any{"type": "string"},
			`^c\0d$`:   map[string]any{"type": "string"},
		},
	}
	ps := qaToolParamsBody(t, params, false)

	top, ok := ps["patternProperties"].(map[string]any)
	if !ok {
		t.Fatalf("patternProperties 丢失: %#v", ps["patternProperties"])
	}
	if _, ok := top[`^a_b_$`]; !ok {
		t.Fatalf("键 ^a\\_b\\_$ 未归一化为 ^a_b_$: %v", top)
	}
	if _, ok := top[`^c\u0000d$`]; !ok {
		t.Fatalf("键 ^c\\0d$ 未归一化为 ^c\\u0000d$: %v", top)
	}
	for k := range top {
		if strings.Contains(k, "_") && strings.Contains(k, `\_`) {
			t.Fatalf("残留未清洗键: %q", k)
		}
	}

	nested := qaProp(t, ps, "nested")
	np, ok := nested["patternProperties"].(map[string]any)
	if !ok || len(np) != 1 {
		t.Fatalf("嵌套 patternProperties 异常: %#v", nested["patternProperties"])
	}
	for k, v := range np {
		if k != `^x_y$` {
			t.Fatalf("嵌套键 = %q want ^x_y$", k)
		}
		sub := qaMap(t, v, "嵌套 patternProperties 值")
		if got := qaStr(t, sub["pattern"], "nested pattern"); got != `q\u0000r` {
			t.Fatalf("嵌套值 pattern = %q want q\\u0000r", got)
		}
		if got := qaStr(t, sub["type"], "nested type"); got != "string" {
			t.Fatalf("嵌套值 type = %q want string", got)
		}
	}
}

// ---------------------------------------------------------------------------
// 规则 B：tuple items
// ---------------------------------------------------------------------------

func TestToolSchemaTupleItemsShape(t *testing.T) {
	t.Run("两元素 → anyOf 且删 additionalItems", func(t *testing.T) {
		params := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pair": map[string]any{
					"type":            "array",
					"items":           []any{map[string]any{"type": "string"}, map[string]any{"type": "integer"}},
					"additionalItems": false,
				},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		pair := qaProp(t, ps, "pair")
		if _, exists := pair["additionalItems"]; exists {
			t.Fatalf("additionalItems 应删除: %v", pair)
		}
		items := qaMap(t, pair["items"], "pair.items")
		anyOf := qaArr(t, items["anyOf"], "pair.items.anyOf")
		if len(anyOf) != 2 {
			t.Fatalf("anyOf 分支数 = %d want 2: %v", len(anyOf), anyOf)
		}
		if got := qaStr(t, qaMap(t, anyOf[1], "anyOf[1]")["type"], "anyOf[1].type"); got != "integer" {
			t.Fatalf("anyOf[1].type = %q want integer", got)
		}
	})

	t.Run("单元素 → 退化为单个 schema", func(t *testing.T) {
		params := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"one": map[string]any{
					"type":            "array",
					"items":           []any{map[string]any{"type": "STRING"}},
					"additionalItems": true,
				},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		one := qaProp(t, ps, "one")
		if _, exists := one["additionalItems"]; exists {
			t.Fatalf("additionalItems 应删除: %v", one)
		}
		items := qaMap(t, one["items"], "one.items")
		if _, hasAnyOf := items["anyOf"]; hasAnyOf {
			t.Fatalf("单元素 tuple 不应产生 anyOf: %v", items)
		}
		if got := qaStr(t, items["type"], "one.items.type"); got != "string" {
			t.Fatalf("单元素 tuple type = %q want string（大小写应被清洗）", got)
		}
	})

	t.Run("零元素 → items 空对象", func(t *testing.T) {
		params := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"empty": map[string]any{"type": "array", "items": []any{}, "additionalItems": false},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		empty := qaProp(t, ps, "empty")
		items := qaMap(t, empty["items"], "empty.items")
		if len(items) != 0 {
			t.Fatalf("空 tuple 应归一化为 {}，got %v", items)
		}
		if _, exists := empty["additionalItems"]; exists {
			t.Fatalf("additionalItems 应删除: %v", empty)
		}
	})

	t.Run("脏元素混合只保留对象元素", func(t *testing.T) {
		params := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"dirty": map[string]any{
					"type": "array",
					"items": []any{
						"not-a-schema",
						map[string]any{"type": "string"},
						42,
						map[string]any{"type": "integer"},
					},
				},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		dirty := qaProp(t, ps, "dirty")
		items := qaMap(t, dirty["items"], "dirty.items")
		anyOf := qaArr(t, items["anyOf"], "dirty.items.anyOf")
		if len(anyOf) != 2 {
			t.Fatalf("脏元素过滤后分支数 = %d want 2: %v", len(anyOf), anyOf)
		}
	})

	t.Run("全部脏元素 → items 空对象", func(t *testing.T) {
		params := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"dirty2": map[string]any{"type": "array", "items": []any{"a", 1, nil}},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		dirty := qaProp(t, ps, "dirty2")
		items := qaMap(t, dirty["items"], "dirty2.items")
		if len(items) != 0 {
			t.Fatalf("全脏 tuple 应归一化为 {}，got %v", items)
		}
	})

	t.Run("对象形态 items 不被误改", func(t *testing.T) {
		params := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"obj": map[string]any{
					"type":  "array",
					"items": map[string]any{"type": "STRING", "pattern": `a\_b`},
				},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		obj := qaProp(t, ps, "obj")
		items := qaMap(t, obj["items"], "obj.items")
		if got := qaStr(t, items["type"], "obj.items.type"); got != "string" {
			t.Fatalf("对象 items.type = %q want string", got)
		}
		if got := qaStr(t, items["pattern"], "obj.items.pattern"); got != "a_b" {
			t.Fatalf("对象 items.pattern = %q want a_b", got)
		}
	})

	t.Run("参数根自身的 tuple items 也会被归一化", func(t *testing.T) {
		params := map[string]any{
			"type":  "array",
			"items": []any{map[string]any{"type": "string"}, map[string]any{"type": "integer"}},
		}
		ps := qaToolParamsBody(t, params, false)
		items := qaMap(t, ps["items"], "root items")
		anyOf := qaArr(t, items["anyOf"], "root items.anyOf")
		if len(anyOf) != 2 {
			t.Fatalf("根级 tuple items 分支数 = %d want 2: %v", len(anyOf), anyOf)
		}
	})
}

// TestToolSchemaTupleElementDeepCleaning 多元素 tuple 产出的 anyOf 分支自身
// 必须继续走规则 A/C（pattern 转义、type 大小写、空 enum、嵌套 tuple）。
//
// 这是本轮的 RED 用例：当前实现把 anyOf 构造成 []map[string]any，
// eachSubSchema 的 `.([]any)` 断言失败 → 分支内 schema 完全跳过清洗。
func TestToolSchemaTupleElementDeepCleaning(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"multi": map[string]any{
				"type": "array",
				"items": []any{
					map[string]any{"type": "STRING", "pattern": `a\_b`, "enum": []any{}},
					map[string]any{"type": "INTEGER"},
				},
			},
			"nested": map[string]any{
				"type": "array",
				"items": []any{
					map[string]any{
						"type":  "array",
						"items": []any{map[string]any{"type": "STRING"}, map[string]any{"type": "NUMBER"}},
					},
					map[string]any{"type": "string"},
				},
			},
		},
	}
	ps := qaToolParamsBody(t, params, false)

	multi := qaProp(t, ps, "multi")
	anyOf := qaArr(t, qaMap(t, multi["items"], "multi.items")["anyOf"], "multi.items.anyOf")
	branch0 := qaMap(t, anyOf[0], "multi.anyOf[0]")
	if got := qaStr(t, branch0["type"], "multi.anyOf[0].type"); got != "string" {
		t.Errorf("多元素 tuple 分支 type = %q want string（大小写未清洗）", got)
	}
	if got := qaStr(t, branch0["pattern"], "multi.anyOf[0].pattern"); got != "a_b" {
		t.Errorf("多元素 tuple 分支 pattern = %q want a_b（\\_ 未清洗，上游会 11129 拒收）", got)
	}
	if _, exists := branch0["enum"]; exists {
		t.Errorf("多元素 tuple 分支空 enum 应删除，仍为 %v", branch0["enum"])
	}

	nested := qaProp(t, ps, "nested")
	nAnyOf := qaArr(t, qaMap(t, nested["items"], "nested.items")["anyOf"], "nested.items.anyOf")
	inner := qaMap(t, nAnyOf[0], "nested.anyOf[0]")
	innerItems := qaMap(t, inner["items"], "nested.anyOf[0].items")
	if _, hasAnyOf := innerItems["anyOf"]; !hasAnyOf {
		t.Errorf("tuple 元素内的嵌套 tuple items 未转换为 anyOf: %v", innerItems)
	}
}

// ---------------------------------------------------------------------------
// 规则 C：形态清洗 + 属性名保护
// ---------------------------------------------------------------------------

func TestToolSchemaPropertyNamesProtected(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"type":     map[string]any{"type": "STRING", "pattern": `a\_b`},
			"required": map[string]any{"type": "array", "items": map[string]any{"type": "STRING"}},
			"enum":     map[string]any{"type": "string", "enum": []any{}},
			"items":    map[string]any{"type": "string"},
			"properties": map[string]any{
				"type":       "object",
				"properties": map[string]any{"inner": map[string]any{"type": "NUMBER"}},
			},
			"anyOf": map[string]any{"type": "string"},
			"$defs": map[string]any{"type": "string"},
		},
		"required": []any{"type", "required", 5, nil},
	}
	ps := qaToolParamsBody(t, params, false)
	props := qaMap(t, ps["properties"], "properties")

	wantNames := []string{"type", "required", "enum", "items", "properties", "anyOf", "$defs"}
	for _, name := range wantNames {
		if _, ok := props[name]; !ok {
			t.Fatalf("属性名 %q 被误删/误改（属性名是用户数据，不得当关键字处理）: %v", name, props)
		}
	}

	// 名为 type 的属性：名称保留，值按 schema 清洗（type 小写、pattern 修转义）。
	typeProp := qaMap(t, props["type"], "properties.type")
	if got := qaStr(t, typeProp["type"], "properties.type.type"); got != "string" {
		t.Errorf("properties.type.type = %q want string", got)
	}
	if got := qaStr(t, typeProp["pattern"], "properties.type.pattern"); got != "a_b" {
		t.Errorf("properties.type.pattern = %q want a_b", got)
	}

	// 名为 enum 的属性：枚举值为空数组 → 该属性 schema 的 enum 关键字被删。
	enumProp := qaMap(t, props["enum"], "properties.enum")
	if _, exists := enumProp["enum"]; exists {
		t.Errorf("properties.enum 的空 enum 关键字应删除")
	}

	// 名为 properties 的属性：其嵌套属性 inner 的 type 被清洗。
	propsProp := qaMap(t, props["properties"], "properties.properties")
	inner := qaMap(t, qaMap(t, propsProp["properties"], "nested properties")["inner"], "inner")
	if got := qaStr(t, inner["type"], "inner.type"); got != "number" {
		t.Errorf("嵌套 inner.type = %q want number", got)
	}

	// 根级 required 只过滤非字符串项，属性名 "type"/"required" 必须保留。
	req := qaArr(t, ps["required"], "required")
	if len(req) != 2 || req[0] != "type" || req[1] != "required" {
		t.Fatalf("required = %v want [type required]", req)
	}
}

// TestToolSchemaSchemaMapKeysProtected $defs / definitions / patternProperties /
// dependentSchemas 的键是用户数据（属性名或正则），不得被当关键字删除或改写；
// 其值必须照常递归清洗。
func TestToolSchemaSchemaMapKeysProtected(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"$defs": map[string]any{
			"type": map[string]any{"type": "STRING"},
			"enum": map[string]any{"type": "STRING"},
		},
		"definitions": map[string]any{
			"required": map[string]any{"type": "STRING"},
		},
		"dependentSchemas": map[string]any{
			"items": map[string]any{"type": "STRING"},
		},
		"patternProperties": map[string]any{
			"type": map[string]any{"type": "STRING"},
			"^x_$": map[string]any{"type": "STRING"},
		},
	}
	ps := qaToolParamsBody(t, params, false)

	for _, key := range []string{"$defs", "definitions", "dependentSchemas", "patternProperties"} {
		m, ok := ps[key].(map[string]any)
		if !ok || len(m) == 0 {
			t.Fatalf("%s 映射丢失/被清空: %#v", key, ps[key])
		}
		for name, v := range m {
			sub := qaMap(t, v, key+"."+name)
			if got := qaStr(t, sub["type"], key+"."+name+".type"); got != "string" {
				t.Errorf("%s.%s 的值未被递归清洗: type=%q want string", key, name, got)
			}
		}
	}
	if _, ok := ps["$defs"].(map[string]any)["enum"]; !ok {
		t.Fatalf("$defs 下名为 enum 的键被误删")
	}
	if _, ok := ps["definitions"].(map[string]any)["required"]; !ok {
		t.Fatalf("definitions 下名为 required 的键被误删")
	}
	if _, ok := ps["dependentSchemas"].(map[string]any)["items"]; !ok {
		t.Fatalf("dependentSchemas 下名为 items 的键被误删")
	}
}

func TestToolSchemaTypeNormalization(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want any // nil 表示 type 键应被删除
	}{
		{"大写转小写", "STRING", "string"},
		{"首尾空白 + 大小写", " Object ", "object"},
		{"合法值不变", "integer", "integer"},
		{"非法字符串删除", "str", nil},
		{"空字符串删除", "", nil},
		{"数组去重保序", []any{"string", "STRING", "number"}, []any{"string", "number"}},
		{"数组单值退化为字符串", []any{"boolean"}, "boolean"},
		{"数组含非法值过滤", []any{"string", "bogus", "null"}, []any{"string", "null"}},
		{"数组全非法删除", []any{"bogus", 1}, nil},
		{"空数组删除", []any{}, nil},
		{"非字符串非数组删除", float64(3), nil},
		{"bool 删除", true, nil},
		{"null 删除", nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			params := map[string]any{
				"type": "object",
				"properties": map[string]any{
					"v": map[string]any{"type": c.in},
				},
			}
			ps := qaToolParamsBody(t, params, false)
			v := qaProp(t, ps, "v")
			got, exists := v["type"]
			if c.want == nil {
				if exists {
					t.Fatalf("type 应删除，仍为 %#v", got)
				}
				return
			}
			if !exists {
				t.Fatalf("type 被误删，want %#v", c.want)
			}
			if jsonSignature(got) != jsonSignature(c.want) {
				t.Fatalf("type = %#v want %#v", got, c.want)
			}
		})
	}
}

func TestToolSchemaRootTypeCase(t *testing.T) {
	params := map[string]any{
		"type":       "OBJECT",
		"properties": map[string]any{"a": map[string]any{"type": "string"}},
	}
	ps := qaToolParamsBody(t, params, false)
	if got := qaStr(t, ps["type"], "root type"); got != "object" {
		t.Fatalf("根 type = %q want object", got)
	}
}

func TestToolSchemaRequiredNormalization(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want any // nil 表示 required 键应被删除
	}{
		{"字符串形态删除", "a", nil},
		{"对象形态删除", map[string]any{"a": 1}, nil},
		{"非字符串项过滤", []any{"a", 1, nil, "b"}, []any{"a", "b"}},
		{"全合法不动", []any{"a", "b"}, []any{"a", "b"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			params := map[string]any{
				"type":       "object",
				"properties": map[string]any{"a": map[string]any{"type": "string"}, "b": map[string]any{"type": "string"}},
				"required":   c.in,
			}
			ps := qaToolParamsBody(t, params, false)
			got, exists := ps["required"]
			if c.want == nil {
				if exists {
					t.Fatalf("required 应删除，仍为 %#v", got)
				}
				return
			}
			arr := qaArr(t, got, "required")
			want := qaArr(t, c.want, "want")
			if len(arr) != len(want) {
				t.Fatalf("required = %v want %v", arr, want)
			}
			for i := range want {
				if arr[i] != want[i] {
					t.Fatalf("required = %v want %v", arr, want)
				}
			}
		})
	}
}

func TestToolSchemaEnumNormalization(t *testing.T) {
	cases := []struct {
		name string
		in   any
		gone bool
	}{
		{"空数组删除", []any{}, true},
		{"非数组删除", "a", true},
		{"对象删除", map[string]any{"a": 1}, true},
		{"null 删除", nil, true},
		{"非空数组保留", []any{"a", "b"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			params := map[string]any{
				"type": "object",
				"properties": map[string]any{
					"v": map[string]any{"type": "string", "enum": c.in},
				},
			}
			ps := qaToolParamsBody(t, params, false)
			v := qaProp(t, ps, "v")
			got, exists := v["enum"]
			if c.gone {
				if exists {
					t.Fatalf("enum 应删除，仍为 %#v", got)
				}
				return
			}
			if !exists {
				t.Fatalf("合法 enum 被误删: want %#v", c.in)
			}
			if jsonSignature(got) != jsonSignature(c.in) {
				t.Fatalf("enum = %#v want %#v", got, c.in)
			}
		})
	}
}

func TestToolSchemaAdditionalProperties(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"closed": map[string]any{"type": "object", "additionalProperties": false},
			"open":   map[string]any{"type": "object", "additionalProperties": true},
			"typed": map[string]any{
				"type":                 "object",
				"additionalProperties": map[string]any{"type": "STRING", "pattern": `a\_b`},
			},
		},
	}
	ps := qaToolParamsBody(t, params, false)

	closed := qaProp(t, ps, "closed")
	if v, ok := closed["additionalProperties"].(bool); !ok || v {
		t.Fatalf("additionalProperties=false 被改动: %#v", closed["additionalProperties"])
	}
	open := qaProp(t, ps, "open")
	if v, ok := open["additionalProperties"].(bool); !ok || !v {
		t.Fatalf("additionalProperties=true 被改动: %#v", open["additionalProperties"])
	}
	typed := qaProp(t, ps, "typed")
	ap := qaMap(t, typed["additionalProperties"], "typed.additionalProperties")
	if got := qaStr(t, ap["type"], "ap.type"); got != "string" {
		t.Fatalf("additionalProperties schema type = %q want string", got)
	}
	if got := qaStr(t, ap["pattern"], "ap.pattern"); got != "a_b" {
		t.Fatalf("additionalProperties schema pattern = %q want a_b", got)
	}
}

// ---------------------------------------------------------------------------
// 规则 D：根对象展平
// ---------------------------------------------------------------------------

func TestToolSchemaFlattenAllOf(t *testing.T) {
	t.Run("allOf + 本地 $ref 合并 properties/required", func(t *testing.T) {
		params := map[string]any{
			"$defs": map[string]any{
				"A": map[string]any{
					"type":       "object",
					"properties": map[string]any{"a": map[string]any{"type": "string"}},
					"required":   []any{"a"},
				},
			},
			"allOf": []any{
				map[string]any{"$ref": "#/$defs/A"},
				map[string]any{
					"type":       "object",
					"properties": map[string]any{"b": map[string]any{"type": "integer"}},
					"required":   []any{"b"},
				},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		if _, exists := ps["allOf"]; exists {
			t.Fatalf("allOf 应删除: %v", ps)
		}
		if got := qaStr(t, ps["type"], "root type"); got != "object" {
			t.Fatalf("根 type = %q want object", got)
		}
		qaProp(t, ps, "a")
		qaProp(t, ps, "b")
		req := qaArr(t, ps["required"], "required")
		if len(req) != 2 || req[0] != "a" || req[1] != "b" {
			t.Fatalf("required = %v want [a b]", req)
		}
		if _, exists := ps["$defs"]; !exists {
			t.Fatalf("$defs 不应被删除")
		}
	})

	t.Run("已有属性不被 allOf 分支覆盖", func(t *testing.T) {
		params := map[string]any{
			"type":       "object",
			"properties": map[string]any{"x": map[string]any{"type": "string"}},
			"allOf": []any{
				map[string]any{
					"type":       "object",
					"properties": map[string]any{"x": map[string]any{"type": "integer"}, "y": map[string]any{"type": "boolean"}},
				},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		x := qaProp(t, ps, "x")
		if got := qaStr(t, x["type"], "x.type"); got != "string" {
			t.Fatalf("已有属性 x 被覆盖为 %q want string", got)
		}
		qaProp(t, ps, "y")
	})
}

func TestToolSchemaFlattenAnyOfOneOf(t *testing.T) {
	t.Run("anyOf 共享同名同定义合并 + required 交集", func(t *testing.T) {
		params := map[string]any{
			"anyOf": []any{
				map[string]any{
					"type": "object",
					"properties": map[string]any{
						"x":      map[string]any{"type": "string"},
						"shared": map[string]any{"type": "string"},
					},
					"required": []any{"x", "shared"},
				},
				map[string]any{
					"type": "object",
					"properties": map[string]any{
						"y":      map[string]any{"type": "integer"},
						"shared": map[string]any{"type": "string"},
					},
					"required": []any{"y", "shared"},
				},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		if _, exists := ps["anyOf"]; exists {
			t.Fatalf("anyOf 应删除: %v", ps)
		}
		qaProp(t, ps, "x")
		qaProp(t, ps, "y")
		shared := qaProp(t, ps, "shared")
		if _, hasAnyOf := shared["anyOf"]; hasAnyOf {
			t.Fatalf("同名同定义应合并为单一定义，got %v", shared)
		}
		req := qaArr(t, ps["required"], "required")
		if len(req) != 1 || req[0] != "shared" {
			t.Fatalf("required = %v want [shared]（仅共同 required）", req)
		}
	})

	t.Run("anyOf 同名不同定义合并为 anyOf 列表", func(t *testing.T) {
		params := map[string]any{
			"anyOf": []any{
				map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}},
				map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "integer"}}},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		x := qaProp(t, ps, "x")
		list := qaArr(t, x["anyOf"], "x.anyOf")
		if len(list) != 2 {
			t.Fatalf("同名不同定义 anyOf 分支数 = %d want 2: %v", len(list), list)
		}
	})

	t.Run("oneOf 单对象分支展平", func(t *testing.T) {
		params := map[string]any{
			"oneOf": []any{
				map[string]any{
					"type":       "object",
					"properties": map[string]any{"only": map[string]any{"type": "string"}},
					"required":   []any{"only"},
				},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		if _, exists := ps["oneOf"]; exists {
			t.Fatalf("oneOf 应删除: %v", ps)
		}
		qaProp(t, ps, "only")
		if req := qaArr(t, ps["required"], "required"); len(req) != 1 || req[0] != "only" {
			t.Fatalf("required = %v want [only]", req)
		}
	})

	t.Run("非对象分支被丢弃、对象分支保留", func(t *testing.T) {
		params := map[string]any{
			"anyOf": []any{
				map[string]any{"type": "string"},
				map[string]any{"type": "null"},
				map[string]any{"type": "object", "properties": map[string]any{"keep": map[string]any{"type": "string"}}},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		if got := qaStr(t, ps["type"], "root type"); got != "object" {
			t.Fatalf("根 type = %q want object", got)
		}
		qaProp(t, ps, "keep")
	})

	t.Run("anyOf 分支内再含 allOf 时递归展平", func(t *testing.T) {
		params := map[string]any{
			"anyOf": []any{
				map[string]any{
					"allOf": []any{
						map[string]any{"type": "object", "properties": map[string]any{"deep": map[string]any{"type": "string"}}},
					},
				},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		qaProp(t, ps, "deep")
		if _, exists := ps["anyOf"]; exists {
			t.Fatalf("anyOf 应删除: %v", ps)
		}
	})
}

func TestToolSchemaFlattenRefEncodings(t *testing.T) {
	t.Run("#/definitions/ 与 ~1/~0 指针解码", func(t *testing.T) {
		params := map[string]any{
			"definitions": map[string]any{
				"Old": map[string]any{
					"type":       "object",
					"properties": map[string]any{"o": map[string]any{"type": "string"}},
				},
			},
			"$defs": map[string]any{
				"a/b": map[string]any{"type": "object", "properties": map[string]any{"slash": map[string]any{"type": "string"}}},
				"a~b": map[string]any{"type": "object", "properties": map[string]any{"tilde": map[string]any{"type": "string"}}},
			},
			"allOf": []any{
				map[string]any{"$ref": "#/definitions/Old"},
				map[string]any{"$ref": "#/$defs/a~1b"},
				map[string]any{"$ref": "#/$defs/a~0b"},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		qaProp(t, ps, "o")
		qaProp(t, ps, "slash")
		qaProp(t, ps, "tilde")
	})

	t.Run("悬空 $ref 不 panic 且不误合并", func(t *testing.T) {
		params := map[string]any{
			"allOf": []any{
				map[string]any{"$ref": "#/$defs/Missing"},
				map[string]any{"type": "object", "properties": map[string]any{"real": map[string]any{"type": "string"}}},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		qaProp(t, ps, "real")
	})
}

func TestToolSchemaCyclicRefTerminates(t *testing.T) {
	params := map[string]any{
		"$defs": map[string]any{
			"A": map[string]any{
				"allOf":      []any{map[string]any{"$ref": "#/$defs/B"}},
				"properties": map[string]any{"a": map[string]any{"type": "string"}},
			},
			"B": map[string]any{
				"allOf":      []any{map[string]any{"$ref": "#/$defs/A"}},
				"properties": map[string]any{"b": map[string]any{"type": "string"}},
			},
		},
		"allOf": []any{map[string]any{"$ref": "#/$defs/A"}},
	}
	done := make(chan map[string]any, 1)
	go func() {
		done <- qaToolParamsBody(t, params, false)
	}()
	select {
	case ps := <-done:
		if got := qaStr(t, ps["type"], "root type"); got != "object" {
			t.Fatalf("根 type = %q want object", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("循环 $ref 展平疑似死循环（10s 未返回）")
	}
}

func TestToolSchemaFlattenDoesNotPolluteDefs(t *testing.T) {
	params := map[string]any{
		"$defs": map[string]any{
			"A": map[string]any{
				"allOf": []any{
					map[string]any{
						"type":       "object",
						"properties": map[string]any{"p": map[string]any{"type": "string"}},
					},
				},
			},
		},
		"allOf": []any{map[string]any{"$ref": "#/$defs/A"}},
	}
	ps := qaToolParamsBody(t, params, false)
	qaProp(t, ps, "p")

	defs := qaMap(t, ps["$defs"], "$defs")
	a := qaMap(t, defs["A"], "$defs.A")
	if _, exists := a["allOf"]; !exists {
		t.Fatalf("$defs.A.allOf 被污染删除（展平必须深拷贝分支）: %v", a)
	}
	if _, exists := a["properties"]; exists {
		t.Fatalf("$defs.A 被就地加上了 properties（展平必须深拷贝分支）: %v", a)
	}
}

func TestToolSchemaFlattenOrderCleans(t *testing.T) {
	params := map[string]any{
		"allOf": []any{
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"code": map[string]any{"type": "STRING", "pattern": `a\_b`, "enum": []any{}},
					"arr": map[string]any{
						"type":            "ARRAY",
						"items":           []any{map[string]any{"type": "STRING"}},
						"additionalItems": false,
					},
				},
				"required": []any{"code", "arr", 7},
			},
		},
	}
	ps := qaToolParamsBody(t, params, false)

	code := qaProp(t, ps, "code")
	if got := qaStr(t, code["type"], "code.type"); got != "string" {
		t.Fatalf("展平字段 code.type = %q want string（规则 C 未收尾）", got)
	}
	if got := qaStr(t, code["pattern"], "code.pattern"); got != "a_b" {
		t.Fatalf("展平字段 code.pattern = %q want a_b", got)
	}
	if _, exists := code["enum"]; exists {
		t.Fatalf("展平字段空 enum 应删除")
	}
	arr := qaProp(t, ps, "arr")
	if got := qaStr(t, arr["type"], "arr.type"); got != "array" {
		t.Fatalf("展平字段 arr.type = %q want array", got)
	}
	if _, exists := arr["additionalItems"]; exists {
		t.Fatalf("展平字段 tuple additionalItems 应删除")
	}
	items := qaMap(t, arr["items"], "arr.items")
	if got := qaStr(t, items["type"], "arr.items.type"); got != "string" {
		t.Fatalf("展平字段 tuple items.type = %q want string", got)
	}
	req := qaArr(t, ps["required"], "required")
	if len(req) != 2 || req[0] != "code" || req[1] != "arr" {
		t.Fatalf("required = %v want [code arr]", req)
	}
}

// ---------------------------------------------------------------------------
// 边界/集成：messages 不动、sanitize 开关、legacy functions、脏 parameters
// ---------------------------------------------------------------------------

func TestToolSchemaMessagesUntouched(t *testing.T) {
	content := `path C:\_dir and NUL \0 and {"pattern":"x\\_y","type":"STRING"}`
	// 用非推理模型隔离 thinking 注入 / reasoning 回填等消息侧改写，只验证
	// schema 清洗不会触碰 messages 正文。
	body, err := json.Marshal(map[string]any{
		"model": "glm-5.2",
		"messages": []any{
			map[string]any{"role": "user", "content": content},
			map[string]any{"role": "assistant", "content": `echo \_ \0`},
		},
		"tools": []any{
			map[string]any{
				"type": "function",
				"function": map[string]any{
					"name": "t",
					"parameters": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"p": map[string]any{"type": "string", "pattern": `a\_b`},
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out := PrepareBodyOptWithEfforts(body, false, nil)
	var in, got map[string]any
	if err := json.Unmarshal(body, &in); err != nil {
		t.Fatalf("unmarshal in: %v", err)
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal out: %v", err)
	}
	inJSON, _ := json.Marshal(in["messages"])
	outJSON, _ := json.Marshal(got["messages"])
	if string(inJSON) != string(outJSON) {
		t.Fatalf("messages 被 schema 清洗改写:\n in=%s\nout=%s", inJSON, outJSON)
	}
	// 工具侧确实被清洗（证明清洗真的跑了）。
	props := qaPath(t, got, "tools", 0, "function", "parameters", "properties", "p")
	if s := qaStr(t, qaMap(t, props, "p")["pattern"], "p.pattern"); s != "a_b" {
		t.Fatalf("工具 pattern 未清洗: %q", s)
	}
}

func TestToolSchemaSanitizeIndependent(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"v": map[string]any{"type": "STRING", "pattern": `a\_b`},
		},
	}
	for _, sanitize := range []bool{false, true} {
		ps := qaToolParamsBody(t, params, sanitize)
		v := qaProp(t, ps, "v")
		if got := qaStr(t, v["type"], "v.type"); got != "string" {
			t.Fatalf("sanitize=%v type = %q want string", sanitize, got)
		}
		if got := qaStr(t, v["pattern"], "v.pattern"); got != "a_b" {
			t.Fatalf("sanitize=%v pattern = %q want a_b", sanitize, got)
		}
	}
}

func TestToolSchemaFunctionsLegacyWrapped(t *testing.T) {
	body, err := json.Marshal(map[string]any{
		"model":    "deepseek-v4.1-flash",
		"messages": []any{},
		"functions": []any{
			map[string]any{
				"name": "legacy",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"v": map[string]any{"type": "STRING", "pattern": `a\_b`},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out := PrepareBodyOptWithEfforts(body, false, nil)
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	props := qaPath(t, m, "tools", 0, "function", "parameters", "properties", "v")
	v := qaMap(t, props, "legacy v")
	if got := qaStr(t, v["type"], "legacy v.type"); got != "string" {
		t.Fatalf("legacy functions type = %q want string", got)
	}
	if got := qaStr(t, v["pattern"], "legacy v.pattern"); got != "a_b" {
		t.Fatalf("legacy functions pattern = %q want a_b", got)
	}
}

func TestToolSchemaNonObjectParametersNoPanic(t *testing.T) {
	body := []byte(`{"model":"deepseek-v4.1-flash","messages":[],"tools":[
		{"type":"function","function":{"name":"a","parameters":"garbage"}},
		{"type":"function","function":{"name":"b","parameters":[]}},
		{"type":"function","function":{"name":"c"}},
		"not-an-object",
		null
	]}`)
	out := PrepareBodyOptWithEfforts(body, false, nil)
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("输出不再是合法 JSON: %v (out=%s)", err, out)
	}
	if tools, ok := m["tools"].([]any); !ok || len(tools) != 5 {
		t.Fatalf("tools 数量变化: %#v", m["tools"])
	}
}

func TestToolSchemaBareToolParameters(t *testing.T) {
	body, err := json.Marshal(map[string]any{
		"model":    "deepseek-v4.1-flash",
		"messages": []any{},
		"tools": []any{
			map[string]any{
				"name": "bare",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"v": map[string]any{"type": "STRING", "pattern": `a\_b`},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out := PrepareBodyOptWithEfforts(body, false, nil)
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	props := qaPath(t, m, "tools", 0, "parameters", "properties", "v")
	v := qaMap(t, props, "bare v")
	if got := qaStr(t, v["type"], "bare v.type"); got != "string" {
		t.Fatalf("裸 parameters type = %q want string", got)
	}
	if got := qaStr(t, v["pattern"], "bare v.pattern"); got != "a_b" {
		t.Fatalf("裸 parameters pattern = %q want a_b", got)
	}
}

// TestToolSchemaRefFlattenWorkBounded_QA_A2 是 QA-A2 冷启动审查补充的 RED 回归用例。
//
// 缺陷：normalizeObjectRoot 对「每层 allOf 含 K 个本地 $ref」的 DAG 按「路径」递归展开，
// maxSchemaRootDepth 只限制递归深度（8），不限制总工作量 → 时间复杂度 K^depth。
// 实测：K=5 时单次 PrepareBody 约 2.6e6 次分配（0.35s）；K=8、请求体仅 2047 字节时
// 单次耗时约 13~14s；K=10 可达分钟级。每个换号重试都会重新执行一遍，构成请求放大 DoS
// （不依赖大 body，8MB MaxBodyBytes 拦不住）。
//
// 用分配次数而非墙钟时间作为工作量代理，避免机器速度导致抖动：线性/记忆化实现下
// 该 schema（9 个 $defs、K=5）应只有千级分配，阈值 200k 留有 100 倍余量。
func TestToolSchemaRefFlattenWorkBounded_QA_A2(t *testing.T) {
	const k = 5
	defs := map[string]any{
		"D0": map[string]any{"type": "object", "properties": map[string]any{"p0": map[string]any{"type": "string"}}},
	}
	for i := 1; i <= 8; i++ {
		branches := make([]any, 0, k)
		for j := 0; j < k; j++ {
			branches = append(branches, map[string]any{"$ref": fmt.Sprintf("#/$defs/D%d", i-1)})
		}
		defs[fmt.Sprintf("D%d", i)] = map[string]any{
			"allOf":      branches,
			"properties": map[string]any{fmt.Sprintf("p%d", i): map[string]any{"type": "string"}},
		}
	}
	body, err := json.Marshal(map[string]any{
		"model":    "m",
		"messages": []any{},
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":       "t",
				"parameters": map[string]any{"$defs": defs, "allOf": []any{map[string]any{"$ref": "#/$defs/D8"}}},
			},
		}},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	const maxAllocs = 200_000
	allocs := testing.AllocsPerRun(1, func() {
		PrepareBodyOptWithEfforts(body, false, nil)
	})
	if allocs > maxAllocs {
		t.Fatalf("$ref 展平工作量随分支数指数放大：allocs=%.0f > %d（K=%d，depth=8；应记忆化/限量）",
			allocs, maxAllocs, k)
	}
}

// ---------------------------------------------------------------------------
// QA-A2 复测（Dev-A 5 项返修回归）
// ---------------------------------------------------------------------------

// qaStringSet 把 required/enum 之类的 []any 字符串数组转成集合。
func qaStringSet(v any) map[string]bool {
	out := map[string]bool{}
	arr, _ := v.([]any)
	for _, e := range arr {
		if s, ok := e.(string); ok {
			out[s] = true
		}
	}
	return out
}

// qaRefDAGParams 构造「每层 K 个 $ref、深度 8」的 DAG（D0..D8，共 9 个属性 p0..p8）。
func qaRefDAGParams(k int) map[string]any {
	defs := map[string]any{
		"D0": map[string]any{"type": "object", "properties": map[string]any{"p0": map[string]any{"type": "string"}}},
	}
	for i := 1; i <= 8; i++ {
		branches := make([]any, 0, k)
		for j := 0; j < k; j++ {
			branches = append(branches, map[string]any{"$ref": fmt.Sprintf("#/$defs/D%d", i-1)})
		}
		defs[fmt.Sprintf("D%d", i)] = map[string]any{
			"allOf":      branches,
			"properties": map[string]any{fmt.Sprintf("p%d", i): map[string]any{"type": "string"}},
		}
	}
	return map[string]any{"$defs": defs, "allOf": []any{map[string]any{"$ref": "#/$defs/D8"}}}
}

// qaPrepareToolBody 把 parameters 包成最小 chat body（供 AllocsPerRun 复用同一份输入）。
func qaPrepareToolBody(t *testing.T, params any) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"model":    "deepseek-v4.1-flash",
		"messages": []any{},
		"tools": []any{map[string]any{
			"type":     "function",
			"function": map[string]any{"name": "t", "parameters": params},
		}},
	})
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return body
}

// TestToolSchemaRefFlattenK8Bounded_QA_A2 P1 回归：K=8 的 $ref DAG 必须在毫秒级完成、
// 分配次数与线性实现同量级（修复前单次约 13~14s / K=5 已 2.6e6 allocs）。
func TestToolSchemaRefFlattenK8Bounded_QA_A2(t *testing.T) {
	params := qaRefDAGParams(8)
	body := qaPrepareToolBody(t, params)

	start := time.Now()
	ps := qaToolParamsBody(t, params, false)
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("K=8 DAG 展平耗时 %v，超过 500ms（疑似组合爆炸回归）", elapsed)
	}
	props := qaMap(t, ps["properties"], "root properties")
	if len(props) != 9 {
		t.Fatalf("K=8 展平后属性数 = %d want 9（p0..p8）", len(props))
	}
	for _, name := range []string{"p0", "p4", "p8"} {
		if _, ok := props[name]; !ok {
			t.Fatalf("缺少展平属性 %q: %v", name, props)
		}
	}

	const maxAllocs = 200_000
	allocs := testing.AllocsPerRun(1, func() {
		PrepareBodyOptWithEfforts(body, false, nil)
	})
	if allocs > maxAllocs {
		t.Fatalf("K=8 DAG 分配次数 = %.0f > %d（应记忆化/限量）", allocs, maxAllocs)
	}
}

// TestToolSchemaRefFlattenMemoNoAlias_QA_A2 P1 回归：同一 $defs 目标被多个分支/重复
// 引用复用 memo 时，不得就地改写 $defs（allOf/properties 结构保持），且多次运行结果确定。
func TestToolSchemaRefFlattenMemoNoAlias_QA_A2(t *testing.T) {
	params := map[string]any{
		"$defs": map[string]any{
			"D0": map[string]any{
				"allOf": []any{
					map[string]any{"properties": map[string]any{"p0": map[string]any{"type": "STRING", "pattern": `a\_b`}}},
				},
				"required":   []any{"p0"},
				"properties": map[string]any{"own0": map[string]any{"type": "string"}},
			},
			"D1": map[string]any{
				"allOf":      []any{map[string]any{"$ref": "#/$defs/D0"}},
				"properties": map[string]any{"p1": map[string]any{"type": "string"}},
				"required":   []any{"p1"},
			},
			"D2": map[string]any{
				"allOf":      []any{map[string]any{"$ref": "#/$defs/D0"}},
				"properties": map[string]any{"p2": map[string]any{"type": "string"}},
			},
		},
		"allOf": []any{
			map[string]any{"$ref": "#/$defs/D1"},
			map[string]any{"$ref": "#/$defs/D1"}, // 同引用重复
			map[string]any{"$ref": "#/$defs/D2"},
		},
	}

	var first string
	for i := 0; i < 5; i++ {
		ps := qaToolParamsBody(t, params, false)
		sig := jsonSignature(ps)
		if i == 0 {
			first = sig
			checkMemoAliasResult(t, ps)
			continue
		}
		if sig != first {
			t.Fatalf("第 %d 次展平结果与首次不一致（memo 别名/顺序不确定）", i)
		}
	}
}

// checkMemoAliasResult 校验 memo 复用后的合并内容与 $defs 原结构。
func checkMemoAliasResult(t *testing.T, ps map[string]any) {
	t.Helper()
	props := qaMap(t, ps["properties"], "root properties")
	for _, name := range []string{"own0", "p0", "p1", "p2"} {
		if _, ok := props[name]; !ok {
			t.Fatalf("缺少展平属性 %q: %v", name, props)
		}
	}
	if got := qaStr(t, qaMap(t, props["p0"], "p0")["pattern"], "p0.pattern"); got != "a_b" {
		t.Fatalf("p0.pattern = %q want a_b", got)
	}
	req := qaStringSet(ps["required"])
	if !req["p0"] || !req["p1"] || len(req) != 2 {
		t.Fatalf("required 应合并且去重 p0/p1, got %v", ps["required"])
	}
	defs := qaMap(t, ps["$defs"], "$defs")
	for _, name := range []string{"D0", "D1", "D2"} {
		d := qaMap(t, defs[name], "$defs."+name)
		if _, ok := d["allOf"]; !ok {
			t.Fatalf("$defs.%s.allOf 被删除（memo 别名污染）: %v", name, d)
		}
	}
	d0 := qaMap(t, defs["D0"], "$defs.D0")
	allOf := qaArr(t, d0["allOf"], "$defs.D0.allOf")
	if len(allOf) != 1 {
		t.Fatalf("$defs.D0.allOf 长度被改写: %d", len(allOf))
	}
	branch0 := qaMap(t, allOf[0], "$defs.D0.allOf[0]")
	if _, ok := qaMap(t, branch0["properties"], "D0.allOf[0].properties")["p0"]; !ok {
		t.Fatalf("$defs.D0.allOf[0].properties.p0 被移走/污染")
	}
}

// TestToolSchemaRootRefAbsorbed_QA_A2 P2-1 回归：根级 $ref 应解析并合并目标
// properties/required（删除 $ref），覆盖链式、目标含 allOf、自身属性优先、悬空/循环/
// 自引用/非 map 目标的安全回退。
func TestToolSchemaRootRefAbsorbed_QA_A2(t *testing.T) {
	t.Run("基本合并并删除根 $ref", func(t *testing.T) {
		params := map[string]any{
			"$defs": map[string]any{"A": map[string]any{
				"type":       "object",
				"properties": map[string]any{"q": map[string]any{"type": "STRING", "pattern": `a\_b`}},
				"required":   []any{"q"},
			}},
			"$ref": "#/$defs/A",
		}
		ps := qaToolParamsBody(t, params, false)
		if _, has := ps["$ref"]; has {
			t.Fatalf("根 $ref 应被消解删除: %v", ps)
		}
		if got := qaStr(t, ps["type"], "root type"); got != "object" {
			t.Fatalf("root type = %q want object", got)
		}
		q := qaProp(t, ps, "q")
		if got := qaStr(t, q["pattern"], "q.pattern"); got != "a_b" {
			t.Fatalf("q.pattern = %q want a_b（展平后应继续走规则 A）", got)
		}
		if req := qaStringSet(ps["required"]); !req["q"] {
			t.Fatalf("required 未合并目标: %v", ps["required"])
		}
	})

	t.Run("链式 $ref A→B", func(t *testing.T) {
		params := map[string]any{
			"$defs": map[string]any{
				"A": map[string]any{"$ref": "#/$defs/B"},
				"B": map[string]any{"type": "object", "properties": map[string]any{"b": map[string]any{"type": "string"}}},
			},
			"$ref": "#/$defs/A",
		}
		ps := qaToolParamsBody(t, params, false)
		qaProp(t, ps, "b")
	})

	t.Run("目标含 allOf 时继续展平", func(t *testing.T) {
		params := map[string]any{
			"$defs": map[string]any{"A": map[string]any{
				"allOf": []any{map[string]any{"properties": map[string]any{"z": map[string]any{"type": "string"}}}},
			}},
			"$ref": "#/$defs/A",
		}
		ps := qaToolParamsBody(t, params, false)
		qaProp(t, ps, "z")
	})

	t.Run("根自身已声明的属性优先", func(t *testing.T) {
		params := map[string]any{
			"$defs": map[string]any{"A": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"x": map[string]any{"type": "integer"},
					"y": map[string]any{"type": "string"},
				},
			}},
			"$ref":       "#/$defs/A",
			"properties": map[string]any{"x": map[string]any{"type": "string"}},
		}
		ps := qaToolParamsBody(t, params, false)
		if got := qaStr(t, qaProp(t, ps, "x")["type"], "x.type"); got != "string" {
			t.Fatalf("根自身属性 x 被目标覆盖为 %q want string", got)
		}
		qaProp(t, ps, "y")
	})

	t.Run("悬空 $ref 不 panic 且保留自身属性", func(t *testing.T) {
		params := map[string]any{
			"$defs":      map[string]any{},
			"$ref":       "#/$defs/Missing",
			"properties": map[string]any{"own": map[string]any{"type": "string"}},
		}
		ps := qaToolParamsBody(t, params, false)
		qaProp(t, ps, "own")
	})

	t.Run("自引用 # 不 panic", func(t *testing.T) {
		params := map[string]any{
			"$ref":       "#",
			"properties": map[string]any{"own": map[string]any{"type": "string"}},
		}
		ps := qaToolParamsBody(t, params, false)
		qaProp(t, ps, "own")
	})

	t.Run("循环 A↔B 不 panic 且不死循环", func(t *testing.T) {
		params := map[string]any{
			"$defs": map[string]any{
				"A": map[string]any{"$ref": "#/$defs/B"},
				"B": map[string]any{"$ref": "#/$defs/A"},
			},
			"$ref": "#/$defs/A",
		}
		done := make(chan map[string]any, 1)
		go func() { done <- qaToolParamsBody(t, params, false) }()
		select {
		case ps := <-done:
			if got := qaStr(t, ps["type"], "root type"); got != "object" {
				t.Fatalf("root type = %q want object", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("根级循环 $ref 疑似死循环（5s 未返回）")
		}
	})

	t.Run("$ref 目标不是 map", func(t *testing.T) {
		params := map[string]any{
			"$defs": map[string]any{"A": "not-a-schema"},
			"$ref":  "#/$defs/A",
		}
		ps := qaToolParamsBody(t, params, false)
		if got := qaStr(t, ps["type"], "root type"); got != "object" {
			t.Fatalf("root type = %q want object", got)
		}
	})
}

// TestToolSchemaUnknownContainerRefCleaned_QA_A2 P2-2 回归：$ref 指向非标准容器
// （x-defs）时，合并进根 properties 的子 schema 必须补跑规则 A/B/C。
func TestToolSchemaUnknownContainerRefCleaned_QA_A2(t *testing.T) {
	params := map[string]any{
		"x-defs": map[string]any{"A": map[string]any{
			"type": "OBJECT",
			"properties": map[string]any{
				"v": map[string]any{"type": "STRING", "pattern": `a\_b`, "enum": []any{}},
				"t": map[string]any{"type": "ARRAY", "items": []any{
					map[string]any{"type": "STRING"},
					map[string]any{"type": "NUMBER"},
				}},
			},
		}},
		"allOf": []any{map[string]any{"$ref": "#/x-defs/A"}},
	}
	ps := qaToolParamsBody(t, params, false)
	v := qaProp(t, ps, "v")
	if got := qaStr(t, v["pattern"], "v.pattern"); got != "a_b" {
		t.Fatalf("非标准容器合并后 pattern = %q want a_b（漏跑规则 A）", got)
	}
	if got := qaStr(t, v["type"], "v.type"); got != "string" {
		t.Fatalf("v.type = %q want string", got)
	}
	if _, has := v["enum"]; has {
		t.Fatalf("v.enum 空数组应删除: %v", v)
	}
	tt := qaProp(t, ps, "t")
	items := qaMap(t, tt["items"], "t.items")
	if _, has := items["anyOf"]; !has {
		t.Fatalf("tuple items 未转 anyOf: %v", items)
	}
	raw, _ := json.Marshal(ps["properties"])
	if strings.Contains(string(raw), `\_`) {
		t.Fatalf("合并后的 properties 仍含非法转义 \\_: %s", raw)
	}
}

// TestToolSchemaPatternPropertiesCollision_QA_A2 P3-1 回归：归一化撞键必须确定性合并
// （排序 + allOf），不得按 map 迭代随机覆盖。
func TestToolSchemaPatternPropertiesCollision_QA_A2(t *testing.T) {
	t.Run("不同定义合并 allOf 且结果确定", func(t *testing.T) {
		params := map[string]any{
			"type": "object",
			"patternProperties": map[string]any{
				`^a\_b$`: map[string]any{"type": "string"},
				`^a_b$`:  map[string]any{"type": "integer"},
			},
		}
		var first string
		for i := 0; i < 20; i++ {
			ps := qaToolParamsBody(t, params, false)
			pp := qaMap(t, ps["patternProperties"], "patternProperties")
			if len(pp) != 1 {
				t.Fatalf("撞键后应只剩 1 个模式, got %v", pp)
			}
			val := qaMap(t, pp[`^a_b$`], "merged value")
			allOf := qaArr(t, val["allOf"], "merged allOf")
			if len(allOf) != 2 {
				t.Fatalf("合并后 allOf 分支数 = %d want 2: %v", len(allOf), allOf)
			}
			types := map[string]bool{}
			for _, b := range allOf {
				types[qaStr(t, qaMap(t, b, "allOf branch")["type"], "branch.type")] = true
			}
			if !types["string"] || !types["integer"] {
				t.Fatalf("allOf 未保留两份定义: %v", allOf)
			}
			raw, _ := json.Marshal(pp)
			if i == 0 {
				first = string(raw)
			} else if string(raw) != first {
				t.Fatalf("第 %d 次输出不确定: %s != %s", i, raw, first)
			}
		}
	})

	t.Run("同定义撞键折叠为单份", func(t *testing.T) {
		params := map[string]any{
			"type": "object",
			"patternProperties": map[string]any{
				`^e\_f$`: map[string]any{"type": "string"},
				`^e_f$`:  map[string]any{"type": "string"},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		pp := qaMap(t, ps["patternProperties"], "patternProperties")
		val := qaMap(t, pp[`^e_f$`], "merged value")
		if _, has := val["allOf"]; has {
			t.Fatalf("同定义不应产生 allOf: %v", val)
		}
		if got := qaStr(t, val["type"], "merged type"); got != "string" {
			t.Fatalf("merged type = %q want string", got)
		}
	})

	t.Run("已有 allOf 时追加分支", func(t *testing.T) {
		params := map[string]any{
			"type": "object",
			"patternProperties": map[string]any{
				`^c\_d$`: map[string]any{"allOf": []any{map[string]any{"type": "string"}}},
				`^c_d$`:  map[string]any{"type": "integer"},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		pp := qaMap(t, ps["patternProperties"], "patternProperties")
		val := qaMap(t, pp[`^c_d$`], "merged value")
		if allOf := qaArr(t, val["allOf"], "merged allOf"); len(allOf) != 2 {
			t.Fatalf("已有 allOf 应追加 cur, len=%d want 2: %v", len(allOf), allOf)
		}
	})
}

// ---------------------------------------------------------------------------
// QA-A3 复测（F1 required 去重/删空；F4 enum 保序去重）
// ---------------------------------------------------------------------------

// qaRequiredStrings 取 required 数组的字符串列表（非字符串项直接判失败）。
func qaRequiredStrings(t *testing.T, v any, ctx string) []string {
	t.Helper()
	arr := qaArr(t, v, ctx)
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		s, ok := e.(string)
		if !ok {
			t.Fatalf("%s 含非字符串项: %#v", ctx, arr)
		}
		out = append(out, s)
	}
	return out
}

// qaWantStrings 比较字符串切片（保序）。
func qaWantStrings(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got=%v want=%v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got=%v want=%v", got, want)
		}
	}
}

// TestToolSchemaRequiredDedupAndEmpty_QA_A3 F1 回归：required 是
// uniqueItems:true + (draft-04/06/07) minItems:1，重复项/空数组都会被上游 11129
// 拒收。覆盖四条曾经绕过展平尾部的路径：根快速路径、根 $ref 合并、嵌套 schema、
// $defs 内部。
func TestToolSchemaRequiredDedupAndEmpty_QA_A3(t *testing.T) {
	strSchema := map[string]any{"type": "string"}

	t.Run("根快速路径：重复项保序去重", func(t *testing.T) {
		params := map[string]any{
			"type":       "object",
			"properties": map[string]any{"a": strSchema, "b": strSchema},
			"required":   []any{"a", "a", "b", "b"},
		}
		ps := qaToolParamsBody(t, params, false)
		qaWantStrings(t, qaRequiredStrings(t, ps["required"], "root required"), "a", "b")
	})

	t.Run("根快速路径：空数组删除", func(t *testing.T) {
		params := map[string]any{
			"type":       "object",
			"properties": map[string]any{"a": strSchema},
			"required":   []any{},
		}
		ps := qaToolParamsBody(t, params, false)
		if _, exists := ps["required"]; exists {
			t.Fatalf("空 required 应删除, got %#v", ps["required"])
		}
	})

	t.Run("非字符串与重复混合", func(t *testing.T) {
		params := map[string]any{
			"type":       "object",
			"properties": map[string]any{"a": strSchema, "b": strSchema},
			"required":   []any{"a", 1, nil, "a", "b"},
		}
		ps := qaToolParamsBody(t, params, false)
		qaWantStrings(t, qaRequiredStrings(t, ps["required"], "root required"), "a", "b")
	})

	t.Run("全脏 required 删除", func(t *testing.T) {
		params := map[string]any{
			"type":       "object",
			"properties": map[string]any{"a": strSchema},
			"required":   []any{1, nil, 2.5},
		}
		ps := qaToolParamsBody(t, params, false)
		if _, exists := ps["required"]; exists {
			t.Fatalf("全脏 required 应删除, got %#v", ps["required"])
		}
	})

	t.Run("嵌套 schema required 去重", func(t *testing.T) {
		params := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"n": map[string]any{
					"type":       "object",
					"properties": map[string]any{"x": strSchema, "y": strSchema},
					"required":   []any{"x", "x", "y", "y"},
				},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		n := qaProp(t, ps, "n")
		qaWantStrings(t, qaRequiredStrings(t, n["required"], "nested required"), "x", "y")
	})

	t.Run("根 $ref 合并撞车去重", func(t *testing.T) {
		params := map[string]any{
			"$defs": map[string]any{"A": map[string]any{
				"type":       "object",
				"properties": map[string]any{"a": strSchema},
				"required":   []any{"a"},
			}},
			"$ref":     "#/$defs/A",
			"required": []any{"a", "a"},
		}
		ps := qaToolParamsBody(t, params, false)
		if _, has := ps["$ref"]; has {
			t.Fatalf("根 $ref 应已消解: %v", ps)
		}
		qaWantStrings(t, qaRequiredStrings(t, ps["required"], "root required"), "a")
		qaProp(t, ps, "a")
	})

	t.Run("$defs 内部 required 去重", func(t *testing.T) {
		params := map[string]any{
			"type":       "object",
			"properties": map[string]any{"a": strSchema},
			"$defs": map[string]any{"A": map[string]any{
				"type":       "object",
				"properties": map[string]any{"d": strSchema},
				"required":   []any{"d", "d"},
			}},
		}
		ps := qaToolParamsBody(t, params, false)
		defs := qaMap(t, ps["$defs"], "$defs")
		a := qaMap(t, defs["A"], "$defs.A")
		qaWantStrings(t, qaRequiredStrings(t, a["required"], "$defs.A.required"), "d")
	})
}

// TestToolSchemaEnumDedup_QA_A3 F4 回归：enum 受 uniqueItems:true 约束，
// 重复项需按 JSON 签名保序去重（不同 JSON 签名如 1 与 "1" 不算重复）。
func TestToolSchemaEnumDedup_QA_A3(t *testing.T) {
	cases := []struct {
		name string
		in   []any
		want []any
	}{
		{"字符串重复保序去重", []any{"a", "a", "b", "a"}, []any{"a", "b"}},
		{"数字与字符串签名不同", []any{1, 1, "1", "1", 2}, []any{1, "1", 2}},
		{
			"对象重复按签名去重",
			[]any{
				map[string]any{"k": 1},
				map[string]any{"k": 1},
				map[string]any{"k": 2},
			},
			[]any{map[string]any{"k": 1}, map[string]any{"k": 2}},
		},
		{"无重复保持不变", []any{"a", "b"}, []any{"a", "b"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			params := map[string]any{
				"type": "object",
				"properties": map[string]any{
					"v": map[string]any{"type": "string", "enum": c.in},
				},
			}
			ps := qaToolParamsBody(t, params, false)
			v := qaProp(t, ps, "v")
			if got, want := jsonSignature(v["enum"]), jsonSignature(c.want); got != want {
				t.Fatalf("enum = %s want %s", got, want)
			}
		})
	}

	t.Run("嵌套 enum 同样去重", func(t *testing.T) {
		params := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"n": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"e": map[string]any{"type": "string", "enum": []any{"x", "x", "y"}},
					},
				},
			},
		}
		ps := qaToolParamsBody(t, params, false)
		e := qaProp(t, qaProp(t, ps, "n"), "e")
		if got, want := jsonSignature(e["enum"]), jsonSignature([]any{"x", "y"}); got != want {
			t.Fatalf("nested enum = %s want %s", got, want)
		}
	})
}

// ---------------------------------------------------------------------------
// QA-A4 F1 复测：$ref 重复扇出 / 互异大分支的预算与去重回归
// ---------------------------------------------------------------------------

// qaFanoutTarget 构造含 n 个字符串属性的对象 schema（扇出目标）。
func qaFanoutTarget(n int) map[string]any {
	props := map[string]any{}
	required := make([]any, 0, n)
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("p%d", i)
		props[name] = map[string]any{"type": "string"}
		required = append(required, name)
	}
	return map[string]any{"type": "object", "properties": props, "required": required}
}

// qaRefFanoutParams 构造「同一 $ref 重复 nBranches 次」的根组合 schema。
func qaRefFanoutParams(mode string, nProps, nBranches int) map[string]any {
	branches := make([]any, 0, nBranches)
	for i := 0; i < nBranches; i++ {
		branches = append(branches, map[string]any{"$ref": "#/$defs/A"})
	}
	return map[string]any{
		"$defs": map[string]any{"A": qaFanoutTarget(nProps)},
		mode:    branches,
	}
}

// qaDistinctBranchParams 构造 n 个互不相同的内联对象分支（同名属性、不同定义），
// 用于验证全局展平预算对「无去重收益」的大量分支同样生效。
func qaDistinctBranchParams(n int) map[string]any {
	branches := make([]any, 0, n)
	for i := 0; i < n; i++ {
		branches = append(branches, map[string]any{
			"properties": map[string]any{
				"p": map[string]any{"type": "string", "description": fmt.Sprintf("d%d", i)},
			},
			"required": []any{"p"},
		})
	}
	return map[string]any{"anyOf": branches}
}

// TestToolSchemaRefFanoutBounded_QA_A4 F1 回归：同一 $ref 在根组合里重复 20000 次
// 必须被去重为 1 个分支，不得按分支数放大分配/耗时（修复前 anyOf 形态约 3.5s /
// 3.66GB 累计分配、allOf 约 200MB 且 required 线性膨胀）。
func TestToolSchemaRefFanoutBounded_QA_A4(t *testing.T) {
	const (
		nBranches = 20000
		nProps    = 100
	)
	for _, mode := range []string{"allOf", "anyOf"} {
		t.Run(mode, func(t *testing.T) {
			params := qaRefFanoutParams(mode, nProps, nBranches)
			body := qaPrepareToolBody(t, params)

			start := time.Now()
			ps := qaToolParamsBody(t, params, false)
			elapsed := time.Since(start)
			// 耗时是粗粒度 smoke 断言（-race 下 JSON 反序列化会放大约一个数量级）；
			// 扇出放大的主判据是下方的分配次数与输出体积。
			if elapsed > 5*time.Second {
				t.Fatalf("%s × %d 重复 $ref 耗时 %v（F1 回归：分支去重或预算失效）", mode, nBranches, elapsed)
			}
			// 语义：去重后仍完整合并目标 properties/required（一次），不是丢弃。
			props := qaMap(t, ps["properties"], "root properties")
			if len(props) != nProps {
				t.Fatalf("%s 展平后属性数 = %d want %d", mode, len(props), nProps)
			}
			if req := qaArr(t, ps["required"], "required"); len(req) != nProps {
				t.Fatalf("%s 展平后 required 数 = %d want %d", mode, len(req), nProps)
			}
			// 输出不得随扇出次数膨胀（等价 schema 去重后输出应恒定在千字节级）。
			out := PrepareBodyOptWithEfforts(body, false, nil)
			if len(out) > 20_000 {
				t.Fatalf("%s 出站体 %d bytes 随扇出膨胀 want < 20000", mode, len(out))
			}
			// 分配上限：body 反序列化约 16 万次分配；修复前同形态达千万级。
			allocs := testing.AllocsPerRun(1, func() {
				PrepareBodyOptWithEfforts(body, false, nil)
			})
			if allocs > 1_000_000 {
				t.Fatalf("%s × %d 重复 $ref allocs=%.0f > 1000000（扇出放大）", mode, nBranches, allocs)
			}
			t.Logf("%s × %d: elapsed=%v allocs=%.0f out=%d", mode, nBranches, elapsed, allocs, len(out))
		})
	}
}

// TestToolSchemaDistinctBranchesBudget_QA_A4 F1 回归：20000 个互不相同的内联分支
// （无法靠去重折叠）必须被全局预算截断，单次展平耗时/分配受控，而不是 O(分支 × 属性)。
func TestToolSchemaDistinctBranchesBudget_QA_A4(t *testing.T) {
	const n = 20000
	params := qaDistinctBranchParams(n)
	body := qaPrepareToolBody(t, params)

	start := time.Now()
	ps := qaToolParamsBody(t, params, false)
	elapsed := time.Since(start)
	// 1.57MB body 反序列化在 -race 下本身就要秒级，这里只做粗粒度 smoke 断言；
	// 预算生效的确定性判据是下方 variants 上限与分配次数。
	if elapsed > 10*time.Second {
		t.Fatalf("互异 %d 分支耗时 %v（预算未生效）", n, elapsed)
	}
	prop := qaProp(t, ps, "p")
	variants := qaArr(t, prop["anyOf"], "properties.p.anyOf")
	if len(variants) == 0 {
		t.Fatalf("预算截断后仍应合并至少一个分支变体: %#v", prop)
	}
	if len(variants) > maxFlattenSteps {
		t.Fatalf("合并变体数 = %d > maxFlattenSteps(%d)（预算未生效）", len(variants), maxFlattenSteps)
	}
	if len(variants) >= n {
		t.Fatalf("合并变体数 = %d，所有分支都被处理（预算未截断）", len(variants))
	}
	out := PrepareBodyOptWithEfforts(body, false, nil)
	if len(out) > 200_000 {
		t.Fatalf("出站体 %d bytes 随分支数膨胀 want < 200000", len(out))
	}
	allocs := testing.AllocsPerRun(1, func() {
		PrepareBodyOptWithEfforts(body, false, nil)
	})
	if allocs > 2_000_000 {
		t.Fatalf("互异 %d 分支 allocs=%.0f > 2000000（分支工作量未受控）", n, allocs)
	}
	t.Logf("distinct × %d: elapsed=%v allocs=%.0f variants=%d out=%d", n, elapsed, allocs, len(variants), len(out))
}

// TestToolSchemaDependenciesValues_QA_A4 F1 附带修复回归：draft-04 `dependencies`
// 的对象值（schema）必须参与 A/B/C 清洗，而属性名数组形态必须原样保留。
func TestToolSchemaDependenciesValues_QA_A4(t *testing.T) {
	params := map[string]any{
		"type":       "object",
		"properties": map[string]any{"a": map[string]any{"type": "string"}},
		"dependencies": map[string]any{
			"a": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"b": map[string]any{"type": "STRING", "pattern": `x\_y`},
					"e": map[string]any{"type": "string", "enum": []any{"v", "v", "w"}},
				},
				"required": []any{"b", "b", 3},
			},
			"c": []any{"d", "e"},
		},
	}
	ps := qaToolParamsBody(t, params, false)
	deps := qaMap(t, ps["dependencies"], "dependencies")

	// 对象值：type 归一化、pattern 转义修复、required 去重且过滤非字符串。
	depSchema := qaMap(t, deps["a"], "dependencies.a")
	if got := qaStr(t, depSchema["type"], "dependencies.a.type"); got != "object" {
		t.Fatalf("dependencies.a.type = %q want object", got)
	}
	b := qaMap(t, qaPath(t, depSchema, "properties", "b"), "dependencies.a.properties.b")
	if got := qaStr(t, b["type"], "dependencies.a.properties.b.type"); got != "string" {
		t.Fatalf("dependencies.a.properties.b.type = %q want string", got)
	}
	if got := qaStr(t, b["pattern"], "dependencies.a.properties.b.pattern"); got != "x_y" {
		t.Fatalf("dependencies.a.properties.b.pattern = %q want x_y", got)
	}
	e := qaMap(t, qaPath(t, depSchema, "properties", "e"), "dependencies.a.properties.e")
	if got, want := jsonSignature(e["enum"]), jsonSignature([]any{"v", "w"}); got != want {
		t.Fatalf("dependencies.a.properties.e.enum = %s want %s", got, want)
	}
	if got, want := jsonSignature(depSchema["required"]), jsonSignature([]any{"b"}); got != want {
		t.Fatalf("dependencies.a.required = %s want %s", got, want)
	}

	// 数组值（属性名列表）是用户数据：一字不动，也不能被当 schema 数组改写。
	if got, want := jsonSignature(deps["c"]), jsonSignature([]any{"d", "e"}); got != want {
		t.Fatalf("dependencies.c = %s want %s（数组形态被改写）", got, want)
	}
}

// ---------------------------------------------------------------------------
// QA-A5 复测：别名扇出（互异 $ref → 同一目标）与元素级工作量预算
// ---------------------------------------------------------------------------

// qaAliasFanoutParams 构造 aliases 个互不相同的本地 $ref 别名（A0..An），全部指向
// 同一个大目标 Big（nProps 个属性 + 同长度 required）。
//
// 这是 QA-A5 F1 的形态：branchKey/memo 按原 ref 字符串去重，别名互异 → 全部 miss，
// 目标被按别名数重复合并；修复后应按「解析后最终目标对象指针」只合并一次。
func qaAliasFanoutParams(mode string, aliases, nProps int) map[string]any {
	props := make(map[string]any, nProps)
	required := make([]any, 0, nProps)
	for i := 0; i < nProps; i++ {
		name := fmt.Sprintf("p%d", i)
		props[name] = map[string]any{"type": "string"}
		required = append(required, name)
	}
	defs := map[string]any{
		"Big": map[string]any{"type": "object", "properties": props, "required": required},
	}
	branches := make([]any, 0, aliases)
	for i := 0; i < aliases; i++ {
		alias := fmt.Sprintf("A%d", i)
		defs[alias] = map[string]any{"$ref": "#/$defs/Big"}
		branches = append(branches, map[string]any{"$ref": "#/$defs/" + alias})
	}
	return map[string]any{"$defs": defs, mode: branches}
}

// qaDistinctTargetParams 构造 branches 个互不相同的本地 $ref 目标，每个目标有
// propsPer 个互异属性：用于验证「分支少、单分支巨大」时元素级工作量预算同样生效。
func qaDistinctTargetParams(mode string, branches, propsPer int) map[string]any {
	defs := make(map[string]any, branches)
	refs := make([]any, 0, branches)
	for i := 0; i < branches; i++ {
		props := make(map[string]any, propsPer)
		for j := 0; j < propsPer; j++ {
			props[fmt.Sprintf("b%d_p%d", i, j)] = map[string]any{"type": "string"}
		}
		name := fmt.Sprintf("T%d", i)
		defs[name] = map[string]any{"type": "object", "properties": props}
		refs = append(refs, map[string]any{"$ref": "#/$defs/" + name})
	}
	return map[string]any{"$defs": defs, mode: refs}
}

// TestToolSchemaAliasFanoutBounded_QA_A5 回归 QA-A5 F1：512 个互异别名
// A0..A511 指向同一个 20,000 属性目标 Big。修复前：别名全部按原 ref 字符串
// 未命中 → 目标被合并 512 次（allOf 的 required 中间切片 512 × 20000、anyOf 的
// 每分支 jsonSignature 512 × 20000），单个约 0.8MB 请求即可拖到分钟级。
//
// 修复后应满足：按最终目标指针只合并一次；元素级预算 maxFlattenWork 截断
// required 追加；alloc 与出站体不随别名数放大。规模固定，-race 下也在秒级内。
func TestToolSchemaAliasFanoutBounded_QA_A5(t *testing.T) {
	const (
		aliases = 512
		nProps  = 20000
	)
	for _, mode := range []string{"allOf", "anyOf"} {
		t.Run(mode, func(t *testing.T) {
			params := qaAliasFanoutParams(mode, aliases, nProps)

			start := time.Now()
			ps := qaToolParamsBody(t, params, false)
			elapsed := time.Since(start)
			// -race 会放大约一个数量级；确定性的放大判据是下方 allocs/required 断言。
			if elapsed > 5*time.Second {
				t.Fatalf("%s 别名扇出耗时 %v（疑似未按最终目标去重）", mode, elapsed)
			}
			props := qaMap(t, ps["properties"], "root properties")
			if len(props) != nProps {
				t.Fatalf("%s 别名去重后仍应完整合并一次目标属性: len(props)=%d want %d", mode, len(props), nProps)
			}
			req := qaArr(t, ps["required"], "required")
			if len(req) == 0 {
				t.Fatalf("%s 别名去重后 required 不应为空", mode)
			}
			// required 受 uniqueItems 约束，去重后不可能超过目标自身条数，更不得按别名数膨胀。
			if len(req) > nProps {
				t.Fatalf("%s required 条数 = %d > 目标自身 %d（别名放大）", mode, len(req), nProps)
			}
			// 属性合并 20000 已耗预算，required 追加必在 maxFlattenWork 处截断。
			// 这是本用例对「按别名重复合并」最确定的判据：未去重/无预算时 required
			// 最终会被去重回 nProps 条，从而落在此断言之外。
			if len(req) >= nProps {
				t.Fatalf("%s required=%d 未受 maxFlattenWork(%d) 截断（元素级预算未生效）", mode, len(req), maxFlattenWork)
			}
			t.Logf("%s aliases=%d nProps=%d: elapsed=%v props=%d required=%d",
				mode, aliases, nProps, elapsed, len(props), len(req))
		})
	}
}

// TestToolSchemaFlattenWorkBudget_QA_A5 回归 QA-A5 F1 的元素级预算：34 个互不
// 相同的 $ref 目标、每个 1000 属性（合计 34000 > maxFlattenWork）。分支去重无法
// 折叠，必须由 maxFlattenWork 在 32768 点处受控截断，而不是合成全部 34000 属性。
//
// 判定只用确定性断言（合并属性数 ≤ maxFlattenWork 且 < 总数）；elapsed 上界放宽到
// 8s 只为兜底「完全失控」——1MB body 的 JSON 往返在 -race 下本身即秒级。
func TestToolSchemaFlattenWorkBudget_QA_A5(t *testing.T) {
	const (
		branches = 34
		propsPer = 1000
		total    = branches * propsPer
	)
	for _, mode := range []string{"allOf", "anyOf"} {
		t.Run(mode, func(t *testing.T) {
			params := qaDistinctTargetParams(mode, branches, propsPer)

			start := time.Now()
			ps := qaToolParamsBody(t, params, false)
			elapsed := time.Since(start)
			if elapsed > 8*time.Second {
				t.Fatalf("%s 互异大分支耗时 %v（预算未生效）", mode, elapsed)
			}
			props := qaMap(t, ps["properties"], "root properties")
			if len(props) == 0 {
				t.Fatalf("%s 预算截断后仍应合并至少一个分支的属性", mode)
			}
			if len(props) > maxFlattenWork {
				t.Fatalf("%s 合并属性数 = %d > maxFlattenWork(%d)（元素级预算未生效）", mode, len(props), maxFlattenWork)
			}
			if len(props) >= total {
				t.Fatalf("%s 合并属性数 = %d，全部 %d 个属性都被处理（预算未截断）", mode, len(props), total)
			}
			t.Logf("%s branches=%d propsPer=%d: elapsed=%v merged=%d",
				mode, branches, propsPer, elapsed, len(props))
		})
	}
}
