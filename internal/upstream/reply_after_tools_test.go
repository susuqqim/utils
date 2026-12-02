// reply_after_tools_test.go QA-A1：11153 "must end with a user message" 的桥接单元测试。
//
// 权威规格（T2.2）：桥接形态是「tool 后跟至少一个 user」，即 tool -> user+，
// 插入后变成 tool -> assistant -> user*。裸 tool 结尾（i == len(msgs)-1）不属于
// 桥接形态，必须返回 false（由上游另外处置），CanReplyAfterTools 用同一守卫镜像判定。
//
// 覆盖：
//   - IsAfterToolsRefusedError 的业务码 / 文案 / 大小写判定；
//   - ReplyAfterToolsOn 在 tool -> user+ 的 tool 之后插入空 assistant（含幂等、不适用形态）；
//   - CanReplyAfterTools 只判定不改写、非法输入不 panic，且与 ReplyAfterToolsOn 同口径；
//   - ReplyAfterTools 无需桥接时字节不变、序列化失败回退；
//   - AfterToolsModelStore 的 realm 隔离 / 归一化 / FIFO 淘汰 / nil 安全 / 并发（-race）。
package upstream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
)

// ratParseMsgs 把 messages JSON 数组解析成 []any。
func ratParseMsgs(t *testing.T, s string) []any {
	t.Helper()
	var v []any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("parse messages: %v body=%s", err, s)
	}
	return v
}

// ratObj 把 messages 包进最小请求体。
func ratObj(msgs []any) map[string]any {
	return map[string]any{"model": "kimi-k3.1-pro", "messages": msgs}
}

// ratRoles 返回消息 role 序列（非 map / 缺字段记空串）。
func ratRoles(msgs []any) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = msgRole(m)
	}
	return out
}

func ratRolesEqual(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// 1) IsAfterToolsRefusedError
// ---------------------------------------------------------------------------

func TestIsAfterToolsRefusedError(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"顶层业务码字符串", `{"code":"11153"}`, true},
		{"嵌套业务码数字", `{"error":{"code":11153}}`, true},
		{"纯文案", `must end with a user message`, true},
		{"大写文案", `MUST END WITH A USER MESSAGE`, true},
		{"空体", ``, false},
		{"近似业务码 11152", `{"code":"11152"}`, false},
		{"无关文案", `{"code":11101,"message":"invalid request"}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := IsAfterToolsRefusedError(c.body); got != c.want {
				t.Fatalf("IsAfterToolsRefusedError(%q) = %v, want %v", c.body, got, c.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 2) ReplyAfterToolsOn：只有 tool -> user+ 才插入
// ---------------------------------------------------------------------------

func TestReplyAfterToolsOn(t *testing.T) {
	cases := []struct {
		name       string
		in         string
		wantOK     bool
		wantRoles  []string
		indexOfNew int // 期望插入位置（wantOK=false 时不检查）
	}{
		{
			name:      "裸 tool 结尾（非桥接形态）",
			in:        `[{"role":"user"},{"role":"tool","tool_call_id":"c1"}]`,
			wantOK:    false,
			wantRoles: []string{"user", "tool"},
		},
		{
			name:       "tool 后跟一个 user",
			in:         `[{"role":"user"},{"role":"tool","tool_call_id":"c1"},{"role":"user"}]`,
			wantOK:     true,
			wantRoles:  []string{"user", "tool", "assistant", "user"},
			indexOfNew: 2,
		},
		{
			name:       "tool 后跟两个 user",
			in:         `[{"role":"user"},{"role":"tool","tool_call_id":"c1"},{"role":"user"},{"role":"user"}]`,
			wantOK:     true,
			wantRoles:  []string{"user", "tool", "assistant", "user", "user"},
			indexOfNew: 2,
		},
		{
			name:      "只有 user",
			in:        `[{"role":"user"}]`,
			wantOK:    false,
			wantRoles: []string{"user"},
		},
		{
			name:      "全 user",
			in:        `[{"role":"user"},{"role":"user"}]`,
			wantOK:    false,
			wantRoles: []string{"user", "user"},
		},
		{
			name:      "尾部 user + assistant",
			in:        `[{"role":"user"},{"role":"assistant","content":"x"}]`,
			wantOK:    false,
			wantRoles: []string{"user", "assistant"},
		},
		{
			name:      "空数组",
			in:        `[]`,
			wantOK:    false,
			wantRoles: []string{},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			obj := ratObj(ratParseMsgs(t, c.in))
			ok := ReplyAfterToolsOn(obj)
			if ok != c.wantOK {
				t.Fatalf("ReplyAfterToolsOn ok=%v want %v", ok, c.wantOK)
			}
			msgs, _ := obj["messages"].([]any)
			if got := ratRoles(msgs); !ratRolesEqual(got, c.wantRoles) {
				t.Fatalf("roles=%v want %v", got, c.wantRoles)
			}
			if c.wantOK && c.indexOfNew >= 0 {
				mm, ok := msgs[c.indexOfNew].(map[string]any)
				if !ok {
					t.Fatalf("插入位置不是对象: %#v", msgs[c.indexOfNew])
				}
				if mm["role"] != "assistant" {
					t.Fatalf("插入位置 role=%v want assistant", mm["role"])
				}
				if mm["content"] != "" {
					t.Fatalf("插入 assistant content=%#v want 空串", mm["content"])
				}
			}
		})
	}

	// missing messages / nil obj / messages 非数组。
	if ReplyAfterToolsOn(nil) {
		t.Fatal("nil obj 应返回 false")
	}
	if ReplyAfterToolsOn(map[string]any{}) {
		t.Fatal("缺 messages 应返回 false")
	}
	if ReplyAfterToolsOn(map[string]any{"messages": "x"}) {
		t.Fatal("messages 非数组应返回 false")
	}
}

func TestReplyAfterToolsOnIdempotent(t *testing.T) {
	obj := ratObj(ratParseMsgs(t, `[{"role":"user"},{"role":"tool","tool_call_id":"c1"},{"role":"user"}]`))
	if !ReplyAfterToolsOn(obj) {
		t.Fatal("第一次应插入")
	}
	msgs, _ := obj["messages"].([]any)
	n := len(msgs)
	if ReplyAfterToolsOn(obj) {
		t.Fatal("第二次应返回 false（幂等）")
	}
	msgs2, _ := obj["messages"].([]any)
	if len(msgs2) != n {
		t.Fatalf("幂等调用改变了长度: %d -> %d", n, len(msgs2))
	}
}

// ---------------------------------------------------------------------------
// 3) CanReplyAfterTools：与 ReplyAfterToolsOn 同口径
// ---------------------------------------------------------------------------

func TestCanReplyAfterTools(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want bool
	}{
		{"裸 tool 结尾（非桥接形态）", `{"messages":[{"role":"user"},{"role":"tool","tool_call_id":"c1"}]}`, false},
		{"tool 后跟一个 user", `{"messages":[{"role":"user"},{"role":"tool","tool_call_id":"c1"},{"role":"user"}]}`, true},
		{"tool 后跟两个 user", `{"messages":[{"role":"user"},{"role":"tool","tool_call_id":"c1"},{"role":"user"},{"role":"user"}]}`, true},
		{"只有 user", `{"messages":[{"role":"user"}]}`, false},
		{"user + assistant", `{"messages":[{"role":"user"},{"role":"assistant"}]}`, false},
		{"JSON null", `null`, false},
		{"空对象", `{}`, false},
		{"非法 JSON", `{`, false},
		{"messages 非数组", `{"messages":"x"}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := CanReplyAfterTools([]byte(c.src)); got != c.want {
				t.Fatalf("CanReplyAfterTools(%s) = %v, want %v", c.src, got, c.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 4) ReplyAfterTools
// ---------------------------------------------------------------------------

func TestReplyAfterTools(t *testing.T) {
	src := []byte(`{"model":"kimi-k3.1-pro","messages":[{"role":"user"},{"role":"tool","tool_call_id":"c1"},{"role":"user"}]}`)
	out, ok := ReplyAfterTools(src)
	if !ok {
		t.Fatal("应发生桥接")
	}
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("桥接输出不是合法 JSON: %v", err)
	}
	msgs, _ := obj["messages"].([]any)
	if got, want := ratRoles(msgs), []string{"user", "tool", "assistant", "user"}; !ratRolesEqual(got, want) {
		t.Fatalf("roles=%v want %v", got, want)
	}

	// 裸 tool 结尾不属于桥接形态：原样返回且字节相同。
	noBridge := []byte(`{"model":"kimi-k3.1-pro","messages":[{"role":"user"},{"role":"tool","tool_call_id":"c1"}]}`)
	got, ok := ReplyAfterTools(noBridge)
	if ok {
		t.Fatal("裸 tool 结尾不应桥接")
	}
	if !bytes.Equal(got, noBridge) {
		t.Fatalf("无需桥接应原样返回，got=%s", got)
	}

	// 非法 JSON：原样返回。
	bad := []byte(`{`)
	got, ok = ReplyAfterTools(bad)
	if ok {
		t.Fatal("非法 JSON 应返回 false")
	}
	if !bytes.Equal(got, bad) {
		t.Fatalf("非法 JSON 应原样返回，got=%s", got)
	}
}

// ---------------------------------------------------------------------------
// 5) AfterToolsModelStore
// ---------------------------------------------------------------------------

func TestAfterToolsModelStoreBasic(t *testing.T) {
	s := NewAfterToolsModelStore()
	if s.Has("cn", "kimi-k3.1-pro") {
		t.Fatal("空 store 不应命中")
	}
	s.Add("cn", "kimi-k3.1-pro")
	if !s.Has("cn", "kimi-k3.1-pro") {
		t.Fatal("Add 后应命中")
	}
	// realm 隔离。
	if s.Has("global", "kimi-k3.1-pro") {
		t.Fatal("realm 必须隔离：global 不应命中 cn")
	}
	// 大小写/空白归一。
	s.Add("global", " Kimi-K3.1-Pro ")
	if !s.Has("global", "kimi-k3.1-pro") {
		t.Fatal("大小写/空白应归一后命中")
	}
	if !s.Has("global", "  KIMI-K3.1-PRO  ") {
		t.Fatal("查询侧也应归一")
	}
	// 空模型忽略。
	s.Add("cn", "")
	s.Add("cn", "   ")
	if s.Has("cn", "") || s.Has("cn", "   ") {
		t.Fatal("空模型不应写入/命中")
	}
	// 重复 Add 不重复（长度不变）。
	s.Add("cn", "kimi-k3.1-pro")
	if got := len(s.order); got != 2 {
		t.Fatalf("order 长度=%d want 2（cn + global 各一条）", got)
	}
}

func TestAfterToolsModelStoreFIFOEviction(t *testing.T) {
	s := NewAfterToolsModelStore()
	const cap = afterToolsStoreCap
	for i := 0; i < cap; i++ {
		s.Add("cn", fmt.Sprintf("m-%03d", i))
	}
	if len(s.order) != cap {
		t.Fatalf("order=%d want %d", len(s.order), cap)
	}
	// 第 cap+1 个 → 最老的 m-000 被淘汰。
	s.Add("cn", fmt.Sprintf("m-%03d", cap))
	if s.Has("cn", "m-000") {
		t.Fatal("最老条目应被 FIFO 淘汰")
	}
	if !s.Has("cn", fmt.Sprintf("m-%03d", cap)) {
		t.Fatal("新条目应存在")
	}
	if !s.Has("cn", "m-001") {
		t.Fatal("次老条目应仍在（只淘汰一个）")
	}
	// 规范：最后 256 条必须全部保留（m-001..m-256）。
	for i := 1; i <= cap; i++ {
		if !s.Has("cn", fmt.Sprintf("m-%03d", i)) {
			t.Fatalf("m-%03d 应仍保留（最后 %d 条全在）", i, cap)
		}
	}
	if len(s.order) != cap || len(s.set) != cap {
		t.Fatalf("淘汰后容量 order=%d set=%d want %d", len(s.order), len(s.set), cap)
	}
}

func TestAfterToolsModelStoreReAddDoesNotRefresh(t *testing.T) {
	s := NewAfterToolsModelStore()
	const cap = afterToolsStoreCap
	// 先加 A，然后补满其余 cap-1 条。
	s.Add("cn", "A")
	for i := 0; i < cap-1; i++ {
		s.Add("cn", fmt.Sprintf("f-%03d", i))
	}
	// 重加 A 不刷新 FIFO 顺序。
	s.Add("cn", "A")
	// 再加一条触发淘汰：A 仍应是最先被淘汰的。
	s.Add("cn", "newest")
	if s.Has("cn", "A") {
		t.Fatal("重复 Add 不应刷新顺序：A 应仍最先被淘汰")
	}
	if !s.Has("cn", "f-000") {
		t.Fatal("f-000 不应被淘汰（只淘汰 A）")
	}
	if !s.Has("cn", "newest") {
		t.Fatal("newest 应存在")
	}
}

func TestAfterToolsModelStoreNilSafe(t *testing.T) {
	var s *AfterToolsModelStore
	if s.Has("cn", "kimi-k3.1-pro") {
		t.Fatal("nil store Has 应为 false")
	}
	s.Add("cn", "kimi-k3.1-pro") // 不应 panic
}

func TestAfterToolsModelStoreConcurrent(t *testing.T) {
	s := NewAfterToolsModelStore()
	const goroutines = 8
	const iterations = 100
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func(g int) {
			defer wg.Done()
			model := fmt.Sprintf("m-%d", g%3) // 有共享键，也有各自键
			own := fmt.Sprintf("own-%d", g)
			for i := 0; i < iterations; i++ {
				s.Add("cn", model)
				s.Add("cn", own)
				_ = s.Has("cn", model)
				_ = s.Has("cn", own)
				_ = s.Has("global", model)
			}
		}(g)
	}
	wg.Wait()
	if !s.Has("cn", "m-0") {
		t.Fatal("并发写入后应存在 m-0")
	}
	for g := 0; g < goroutines; g++ {
		if !s.Has("cn", fmt.Sprintf("own-%d", g)) {
			t.Fatalf("并发写入后应存在 own-%d", g)
		}
	}
}
