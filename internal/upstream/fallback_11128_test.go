package upstream

// P1-3 独立 QA：动态 11128 降级纯函数与有界缓存。全部为确定性断言。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"workbuddy2api/internal/auth"
)

// ---------------------------------------------------------------------------
// SystemKeyHash
// ---------------------------------------------------------------------------

func fbObj(msgs ...any) map[string]any {
	return map[string]any{"messages": msgs}
}

func TestSystemKeyHashEmptyCases(t *testing.T) {
	cases := []map[string]any{
		nil,
		{},
		{"messages": []any{}},
		fbObj(msg("user", "only user")),
		fbObj(msg("system", defaultSystemPrompt)),
		fbObj(msg("system", "   ")),
		fbObj(msg("system", " \n\t ")),
		fbObj(msg("developer", defaultSystemPrompt)),
	}
	for i, obj := range cases {
		if got := SystemKeyHash(obj); got != "" {
			t.Errorf("case %d: SystemKeyHash = %q, want empty", i, got)
		}
	}
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func TestSystemKeyHashDeterministicAndSensitive(t *testing.T) {
	base := fbObj(msg("system", "sys alpha"))
	h1 := SystemKeyHash(base)
	h2 := SystemKeyHash(base)
	if !isLowerHex64(h1) {
		t.Fatalf("SystemKeyHash 非 64 位小写 hex: %q", h1)
	}
	if h1 != h2 {
		t.Fatalf("同输入两次哈希不同: %q vs %q", h1, h2)
	}
	if other := SystemKeyHash(fbObj(msg("system", "sys beta"))); other == h1 {
		t.Fatal("不同 system 文本哈希相同")
	}
	// developer 与 system 同文本必须同指纹。
	if dev := SystemKeyHash(fbObj(msg("developer", "sys alpha"))); dev != h1 {
		t.Fatalf("developer 未计入 system 指纹: %q vs %q", dev, h1)
	}
	// 顺序敏感（用 \n 连接）。
	ab := SystemKeyHash(fbObj(msg("system", "A"), msg("system", "B")))
	ba := SystemKeyHash(fbObj(msg("system", "B"), msg("system", "A")))
	if ab == ba {
		t.Fatal("system 消息顺序未影响指纹")
	}
	// 多模态 text part 拼接口径：part 间以 \n 连接，丢弃非 text part。
	mm := fbObj(msg("system", []any{
		map[string]any{"type": "text", "text": "A"},
		map[string]any{"text": "B"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "x"}},
	}))
	if got := SystemKeyHash(mm); got != SystemKeyHash(fbObj(msg("system", "A\nB"))) {
		t.Fatalf("多模态 system 指纹口径不一致: %q", got)
	}
}

func TestSystemKeyHashWhitespaceNormalized(t *testing.T) {
	// 首尾空白在指纹计算前被裁剪：同一 system 语义 -> 同一指纹。
	if a, b := SystemKeyHash(fbObj(msg("system", "  alpha  "))), SystemKeyHash(fbObj(msg("system", "alpha"))); a != b {
		t.Errorf("首尾空白未归一: %q vs %q", a, b)
	}
	// 默认 system 即使被空白包裹也视为"无有效 system 指令"。
	if got := SystemKeyHash(fbObj(msg("system", "  "+defaultSystemPrompt+"  "))); got != "" {
		t.Errorf("带空白的默认 system 应返回空指纹: %q", got)
	}
}

// ---------------------------------------------------------------------------
// CommaPausedOn
// ---------------------------------------------------------------------------

func TestCommaPausedOnRoles(t *testing.T) {
	const identity = "You are a coding agent running on Foo"
	const want = "You are a coding agent, running on Foo"

	cases := []struct {
		name        string
		role        string
		wantChanged bool
		wantTouched bool
	}{
		{"system", "system", true, true},
		{"developer", "developer", true, true},
		{"assistant", "assistant", true, false},
		{"user 永不改", "user", false, false},
		{"tool 永不改", "tool", false, false},
	}
	for _, c := range cases {
		obj := fbObj(msg(c.role, identity))
		changed, touched := CommaPausedOn(obj)
		if changed != c.wantChanged || touched != c.wantTouched {
			t.Errorf("%s: changed=%v touched=%v, want %v/%v", c.name, changed, touched, c.wantChanged, c.wantTouched)
		}
		got := obj["messages"].([]any)[0].(map[string]any)["content"]
		if c.wantChanged {
			if got != want {
				t.Errorf("%s: content = %q, want %q", c.name, got, want)
			}
		} else if got != identity {
			t.Errorf("%s: content 被改写 = %q", c.name, got)
		}
	}
}

// TestCommaPausedOnRoleCaseAndWhitespace 钉住角色判定的宽松口径：
// system/developer/assistant 大小写与首尾空白不影响命中；user/tool 永不触碰。
func TestCommaPausedOnRoleCaseAndWhitespace(t *testing.T) {
	const identity = "You are a coding agent running on Foo"
	const want = "You are a coding agent, running on Foo"
	for _, role := range []string{" System ", "SYSTEM", "Developer", "developer ", "Assistant", "assistant "} {
		obj := fbObj(msg(role, identity))
		changed, touched := CommaPausedOn(obj)
		if !changed {
			t.Errorf("role %q 应命中补逗号", role)
			continue
		}
		isAssistant := strings.EqualFold(strings.TrimSpace(role), "assistant")
		if touched == isAssistant {
			t.Errorf("role %q: touched=%v, assistant=%v（touchedSystem 只应反映 system/developer）", role, touched, isAssistant)
		}
		if got := obj["messages"].([]any)[0].(map[string]any)["content"]; got != want {
			t.Errorf("role %q content = %q, want %q", role, got, want)
		}
	}
	for _, role := range []string{"user", "tool", "User", "Tool"} {
		obj := fbObj(msg(role, identity))
		if changed, touched := CommaPausedOn(obj); changed || touched {
			t.Errorf("role %q 不应被改写: changed/touched=%v/%v", role, changed, touched)
		}
	}
}

func TestCommaPausedOnVariants(t *testing.T) {
	cases := []struct{ in, want string }{
		{"You are a coding agent powered by Foo", "You are a coding agent, powered by Foo"},
		{"You are a coding agent running on Foo", "You are a coding agent, running on Foo"},
		{"You are the assistant built on Foo", "You are the assistant, built on Foo"},
		{"You are an AI assistant based on Foo", "You are an AI assistant, based on Foo"},
	}
	for _, c := range cases {
		obj := fbObj(msg("system", c.in))
		changed, touched := CommaPausedOn(obj)
		if !changed || !touched {
			t.Errorf("%q: changed/touched = %v/%v, want true/true", c.in, changed, touched)
		}
		if got := obj["messages"].([]any)[0].(map[string]any)["content"]; got != c.want {
			t.Errorf("%q -> %q, want %q", c.in, got, c.want)
		}
	}
}

func TestCommaPausedOnMultimodalAndIdempotent(t *testing.T) {
	img := map[string]any{"type": "image_url", "image_url": map[string]any{"url": "http://x"}}
	obj := fbObj(msg("system", []any{
		map[string]any{"type": "text", "text": "You are a coding agent running on Foo"},
		img,
	}))
	changed, touched := CommaPausedOn(obj)
	if !changed || !touched {
		t.Fatalf("多模态 system changed/touched = %v/%v", changed, touched)
	}
	parts := obj["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if parts[0].(map[string]any)["text"] != "You are a coding agent, running on Foo" {
		t.Errorf("text part = %q", parts[0].(map[string]any)["text"])
	}
	if !reflect.DeepEqual(parts[1], img) {
		t.Errorf("image part 被改写: %v", parts[1])
	}
	// 幂等：第二次调用不得再改。
	if changed, touched := CommaPausedOn(obj); changed || touched {
		t.Errorf("非幂等：第二次 changed/touched=%v/%v", changed, touched)
	}
}

func TestCommaPausedOnNoMatchAndNil(t *testing.T) {
	if changed, touched := CommaPausedOn(nil); changed || touched {
		t.Errorf("nil obj: changed/touched=%v/%v", changed, touched)
	}
	const plain = "You are a helpful assistant without brand."
	obj := fbObj(msg("system", plain), msg("user", plain))
	if changed, touched := CommaPausedOn(obj); changed || touched {
		t.Errorf("无匹配文本被改写: changed/touched=%v/%v", changed, touched)
	}
	if got := obj["messages"].([]any)[0].(map[string]any)["content"]; got != plain {
		t.Errorf("无匹配文本 content 被改: %q", got)
	}
}

// ---------------------------------------------------------------------------
// CanCommaPause
// ---------------------------------------------------------------------------

func TestCanCommaPause(t *testing.T) {
	trueBody := `{"messages":[{"role":"system","content":"You are a coding agent running on Foo"},{"role":"user","content":"hi"}]}`
	cases := []struct {
		name string
		src  string
		want bool
	}{
		{"system 命中", trueBody, true},
		{"null", "null", false},
		{"空对象", "{}", false},
		{"数组", "[]", false},
		{"非法 JSON", "{", false},
		{"无匹配", `{"messages":[{"role":"system","content":"plain"}]}`, false},
		{"仅 user 命中", `{"messages":[{"role":"user","content":"You are a coding agent running on Foo"}]}`, false},
	}
	for _, c := range cases {
		if got := CanCommaPause([]byte(c.src)); got != c.want {
			t.Errorf("%s: CanCommaPause = %v, want %v", c.name, got, c.want)
		}
	}
	// 不得改写输入 src。
	src := []byte(trueBody)
	before := append([]byte(nil), src...)
	_ = CanCommaPause(src)
	if !reflect.DeepEqual(src, before) {
		t.Errorf("CanCommaPause 改写了输入: %s", src)
	}
	// 非法/非对象输入同样不得改写（解析出的是新 map，绝不动 src 字节）。
	for _, raw := range []string{"{", "[]", "null", "123", `"str"`} {
		src := []byte(raw)
		before := append([]byte(nil), src...)
		if CanCommaPause(src) {
			t.Errorf("输入 %q 不应判定可补逗号", raw)
		}
		if !reflect.DeepEqual(src, before) {
			t.Errorf("CanCommaPause 改写了非法输入 %q: %s", raw, src)
		}
	}
}

// ---------------------------------------------------------------------------
// SystemAsUserOn
// ---------------------------------------------------------------------------

func TestSystemAsUserLeadingMerge(t *testing.T) {
	lead1 := msg("system", "S1")
	lead2 := msg("developer", "S2")
	target := msg("user", "U")
	obj := fbObj(lead1, lead2, target)
	if !SystemAsUserOn(obj) {
		t.Fatal("SystemAsUserOn 应返回 true")
	}
	msgs := obj["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages len = %d, want 2: %v", len(msgs), msgs)
	}
	sys := msgs[0].(map[string]any)
	if sys["role"] != "system" || sys["content"] != defaultSystemPrompt {
		t.Errorf("result[0] 不是默认 system: %v", sys)
	}
	wantUser := "<instructions>\nS1\n\nS2\n</instructions>\n\nU"
	if got := msgs[1].(map[string]any)["content"]; got != wantUser {
		t.Errorf("合并 user content = %q, want %q", got, wantUser)
	}
	// 原消息 map 不被就地修改。
	if lead1["role"] != "system" || lead1["content"] != "S1" || lead2["role"] != "developer" {
		t.Errorf("原 system 消息被修改: %v / %v", lead1, lead2)
	}
	// 合并目标 user 是克隆体：改输出不得污染输入 map。
	msgs[1].(map[string]any)["content"] = "mutated"
	if target["content"] != "U" {
		t.Errorf("合并目标 user map 被输出别名污染: %v", target)
	}
}

func TestSystemAsUserNoUser(t *testing.T) {
	obj := fbObj(msg("system", "S"))
	if !SystemAsUserOn(obj) {
		t.Fatal("无 user 时应补一条 user")
	}
	msgs := obj["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages len = %d, want 2", len(msgs))
	}
	if msgs[0].(map[string]any)["role"] != "system" {
		t.Errorf("result[0] 不是 system: %v", msgs[0])
	}
	u := msgs[1].(map[string]any)
	if u["role"] != "user" || u["content"] != "<instructions>\nS\n</instructions>" {
		t.Errorf("补位 user = %v", u)
	}
}

func TestSystemAsUserMidConversationClone(t *testing.T) {
	mid := msg("system", "mid")
	obj := fbObj(msg("user", "hi"), mid, msg("assistant", "yo"))
	if !SystemAsUserOn(obj) {
		t.Fatal("中段 system 应被降级为 user")
	}
	msgs := obj["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("messages len = %d, want 4: %v", len(msgs), msgs)
	}
	if msgs[0].(map[string]any)["content"] != defaultSystemPrompt {
		t.Errorf("result[0] 不是默认 system: %v", msgs[0])
	}
	clone := msgs[2].(map[string]any)
	if clone["role"] != "user" || clone["content"] != "mid" {
		t.Errorf("中段 system 未转为 user: %v", clone)
	}
	// 原 map 不被原地改写，且克隆体与原 map 解耦。
	if mid["role"] != "system" {
		t.Errorf("原中段 system map 被修改: %v", mid)
	}
	clone["content"] = "changed"
	if mid["content"] != "mid" {
		t.Errorf("中段克隆体与原始 map 仍共享内容: %v", mid)
	}
}

// TestSystemAsUserLeadAndMidSystem 覆盖"前导 system 合并 + 会话中段 system 降级"同时出现的组合：
// 前导说明并入首条 user，中段 system 克隆为 user，队首补默认 system，原 map 全部不动。
func TestSystemAsUserLeadAndMidSystem(t *testing.T) {
	lead := msg("system", "S")
	user := msg("user", "U")
	mid := msg("system", "M")
	obj := fbObj(lead, user, mid)
	if !SystemAsUserOn(obj) {
		t.Fatal("期望改写")
	}
	msgs := obj["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages len = %d, want 3: %v", len(msgs), msgs)
	}
	if head := msgs[0].(map[string]any); head["role"] != "system" || head["content"] != defaultSystemPrompt {
		t.Errorf("result[0] 不是默认 system: %v", head)
	}
	if got := msgs[1].(map[string]any)["content"]; got != "<instructions>\nS\n</instructions>\n\nU" {
		t.Errorf("合并 user content = %q", got)
	}
	if midOut := msgs[2].(map[string]any); midOut["role"] != "user" || midOut["content"] != "M" {
		t.Errorf("中段 system 未克隆为 user: %v", midOut)
	}
	// 原 map 逐字段不变。
	if lead["role"] != "system" || lead["content"] != "S" || mid["role"] != "system" || mid["content"] != "M" || user["content"] != "U" {
		t.Errorf("输入消息被原地修改: lead=%v user=%v mid=%v", lead, user, mid)
	}
}

func TestSystemAsUserNoopCases(t *testing.T) {
	// 只有默认 system + 无中段 system：无需搬运。
	obj := fbObj(msg("system", defaultSystemPrompt), msg("user", "hi"))
	if SystemAsUserOn(obj) {
		t.Error("仅默认 system 且无中段 system 时应返回 false")
	}
	// 完全无 system。
	obj2 := fbObj(msg("user", "hi"), msg("assistant", "yo"))
	if SystemAsUserOn(obj2) {
		t.Error("无 system 时应返回 false")
	}
	if SystemAsUserOn(nil) {
		t.Error("nil obj 应返回 false")
	}
	empty := map[string]any{}
	if SystemAsUserOn(empty) {
		t.Error("空 map 应返回 false")
	}
}

func TestSystemAsUserMultimodalUserContent(t *testing.T) {
	parts := []any{map[string]any{"type": "text", "text": "U"}}
	obj := fbObj(msg("system", "S"), msg("user", parts))
	if !SystemAsUserOn(obj) {
		t.Fatal("多模态 user 应可合并 instructions")
	}
	msgs := obj["messages"].([]any)
	content := msgs[1].(map[string]any)["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("user parts len = %d, want 2: %v", len(content), content)
	}
	if content[0].(map[string]any)["text"] != "<instructions>\nS\n</instructions>" {
		t.Errorf("prepend part = %v", content[0])
	}
	if content[1].(map[string]any)["text"] != "U" {
		t.Errorf("原 part 被改: %v", content[1])
	}
	// 输入 parts 切片不得被 alias 修改。
	if len(parts) != 1 || parts[0].(map[string]any)["text"] != "U" {
		t.Errorf("输入 parts 被改写: %v", parts)
	}
}

func TestSystemAsUserDoesNotAliasMessagesSlice(t *testing.T) {
	obj := fbObj(msg("system", "S"), msg("user", "U"))
	orig := obj["messages"].([]any)
	if !SystemAsUserOn(obj) {
		t.Fatal("期望改写")
	}
	out := obj["messages"].([]any)
	if reflect.ValueOf(orig).Pointer() == reflect.ValueOf(out).Pointer() {
		t.Error("输出 messages 与输入共享底层数组")
	}
	// 修改输出首条 system 不应影响输入切片。
	out[0].(map[string]any)["content"] = "mutated"
	if got := orig[0].(map[string]any)["content"]; got != "S" {
		t.Errorf("输入消息 map 被输出别名污染: %q", got)
	}
}

// ---------------------------------------------------------------------------
// SystemFallbackStore
// ---------------------------------------------------------------------------

func TestSystemFallbackStoreBasics(t *testing.T) {
	s := NewSystemFallbackStore()
	if got := s.Mode("cn", "h1"); got != FallbackNone {
		t.Fatalf("初始 Mode = %v", got)
	}
	s.MarkComma("cn", "h1")
	if got := s.Mode("cn", "h1"); got != FallbackCommaPaused {
		t.Fatalf("MarkComma 后 Mode = %v", got)
	}
	// realm 隔离。
	if got := s.Mode("global", "h1"); got != FallbackNone {
		t.Fatalf("realm 隔离失效: %v", got)
	}
	// refused 优先于 comma。
	s.MarkSystemAsUser("cn", "h1")
	if got := s.Mode("cn", "h1"); got != FallbackSystemAsUser {
		t.Fatalf("MarkSystemAsUser 后 Mode = %v", got)
	}
	// MarkSystemAsUser 从 comma 表移除。
	s.mu.Lock()
	_, stillComma := s.comma[systemFallbackKey("cn", "h1")]
	s.mu.Unlock()
	if stillComma {
		t.Error("MarkSystemAsUser 未移除 comma 条目")
	}
	// refused 后再 MarkComma 是 no-op。
	s.MarkComma("cn", "h1")
	if got := s.Mode("cn", "h1"); got != FallbackSystemAsUser {
		t.Fatalf("refused 后 MarkComma 回退到 %v", got)
	}
}

func TestSystemFallbackStoreEmptyHashAndNil(t *testing.T) {
	s := NewSystemFallbackStore()
	s.MarkComma("cn", "")
	s.MarkSystemAsUser("cn", "")
	if got := s.Mode("cn", ""); got != FallbackNone {
		t.Fatalf("空 hash Mode = %v", got)
	}
	s.mu.Lock()
	nComma, nRefused := len(s.comma), len(s.refused)
	s.mu.Unlock()
	if nComma != 0 || nRefused != 0 {
		t.Errorf("空 hash 落入缓存: comma=%d refused=%d", nComma, nRefused)
	}
	var nilStore *SystemFallbackStore
	nilStore.MarkComma("cn", "h")
	nilStore.MarkSystemAsUser("cn", "h")
	if got := nilStore.Mode("cn", "h"); got != FallbackNone {
		t.Errorf("nil store Mode = %v", got)
	}
}

func TestSystemFallbackStoreFIFOCap(t *testing.T) {
	s := NewSystemFallbackStore()
	for i := 0; i < 300; i++ {
		s.MarkComma("cn", fmt.Sprintf("h%03d", i))
	}
	s.mu.Lock()
	n := len(s.comma)
	s.mu.Unlock()
	if n > systemFallbackCap {
		t.Fatalf("comma 表超限: %d > %d", n, systemFallbackCap)
	}
	if got := s.Mode("cn", "h000"); got != FallbackNone {
		t.Errorf("最老 key 未被 FIFO 淘汰: %v", got)
	}
	if got := s.Mode("cn", "h043"); got != FallbackNone {
		t.Errorf("第 44 个 key 应被淘汰: %v", got)
	}
	if got := s.Mode("cn", "h044"); got != FallbackCommaPaused {
		t.Errorf("首个保留 key 丢失: %v", got)
	}
	if got := s.Mode("cn", "h299"); got != FallbackCommaPaused {
		t.Errorf("最新 key 丢失: %v", got)
	}
}

func TestSystemFallbackStoreRefusedFIFOCap(t *testing.T) {
	// refused 表与 comma 表各自独立受 256 上限约束；升级写入同样按 FIFO 淘汰。
	s := NewSystemFallbackStore()
	for i := 0; i < 300; i++ {
		s.MarkSystemAsUser("cn", fmt.Sprintf("r%03d", i))
	}
	s.mu.Lock()
	n := len(s.refused)
	q := len(s.refusedQ)
	s.mu.Unlock()
	if n > systemFallbackCap {
		t.Fatalf("refused 表超限: %d > %d", n, systemFallbackCap)
	}
	if q > 4*systemFallbackCap {
		t.Fatalf("refused 队列无界增长: %d", q)
	}
	if got := s.Mode("cn", "r000"); got != FallbackNone {
		t.Errorf("refused 最老 key 未被 FIFO 淘汰: %v", got)
	}
	if got := s.Mode("cn", "r043"); got != FallbackNone {
		t.Errorf("refused 第 44 个 key 应被淘汰: %v", got)
	}
	if got := s.Mode("cn", "r044"); got != FallbackSystemAsUser {
		t.Errorf("refused 首个保留 key 丢失: %v", got)
	}
	if got := s.Mode("cn", "r299"); got != FallbackSystemAsUser {
		t.Errorf("refused 最新 key 丢失: %v", got)
	}
}

func TestSystemFallbackStoreConcurrent(t *testing.T) {
	s := NewSystemFallbackStore()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				realm := "cn"
				if i%2 == 0 {
					realm = "global"
				}
				h := fmt.Sprintf("h-%d-%d", g, i%17)
				s.MarkComma(realm, h)
				_ = s.Mode(realm, h)
				if i%3 == 0 {
					s.MarkSystemAsUser(realm, h)
				}
				if i%5 == 0 {
					s.MarkComma(realm, h+"-x")
				}
			}
		}(g)
	}
	wg.Wait()
	s.mu.Lock()
	nComma, nRefused := len(s.comma), len(s.refused)
	qComma, qRefused := len(s.commaQ), len(s.refusedQ)
	s.mu.Unlock()
	if nComma > systemFallbackCap || nRefused > systemFallbackCap {
		t.Fatalf("并发后表超限: comma=%d refused=%d", nComma, nRefused)
	}
	if qComma > 4*systemFallbackCap || qRefused > 4*systemFallbackCap {
		t.Fatalf("并发后队列无界增长: commaQ=%d refusedQ=%d", qComma, qRefused)
	}
}

// ---------------------------------------------------------------------------
// IsDynamic11128FallbackCandidate
// ---------------------------------------------------------------------------

func TestIsDynamic11128FallbackCandidate(t *testing.T) {
	cases := []struct {
		name   string
		status int
		kind   ErrKind
		want   bool
	}{
		{"400 + channel refused", 400, ErrChannelRefused, true},
		{"403 + channel refused", 403, ErrChannelRefused, false},
		{"500 + server", 500, ErrServer, false},
		{"400 + content blocked", 400, ErrContentBlocked, false},
		{"400 + bad params", 400, ErrBadParams, false},
		{"400 + client", 400, ErrClient, false},
		{"200 + none", 200, ErrNone, false},
	}
	for _, c := range cases {
		if got := IsDynamic11128FallbackCandidate(c.status, c.kind, `{"code":11128,"msg":"request illegal"}`); got != c.want {
			t.Errorf("%s: IsDynamic11128FallbackCandidate = %v, want %v", c.name, got, c.want)
		}
	}
}

// ---------------------------------------------------------------------------
// 客户端单 pass 钩子：诊断回填 / 脱敏开关 / 与 extra_fields 的先后顺序
// ---------------------------------------------------------------------------

// fbCaptureClient 记录每次出站 body，并回 200（调用方不读 SSE，只看 status）。
func fbCaptureClient(captured *[]string) *Client {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		*captured = append(*captured, string(b))
		return jsonResp(http.StatusOK, "data: [DONE]\n\n"), nil
	})
	return c
}

func TestClientFallbackHookDiagnosticsAndSanitizeGate(t *testing.T) {
	a := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	const body = `{"model":"glm-5.3","messages":[{"role":"system","content":"You are a coding agent running on Foo"},{"role":"user","content":"hi"}]}`

	t.Run("force comma 命中并回填诊断", func(t *testing.T) {
		var captured []string
		c := fbCaptureClient(&captured)
		c.SanitizeFingerprints.Store(true)
		staleHash := "stale-hash"
		staleMode := FallbackNone
		staleTouched := false
		meta := ChatMeta{
			ForceSystemFallback:   FallbackCommaPaused,
			SystemKeyHashOut:      &staleHash,
			SystemFallbackApplied: &staleMode,
			CommaTouchedSystem:    &staleTouched,
		}
		rc, status, _, _, err := c.ChatStreamContextEx(context.Background(), a, []byte(body), "", meta)
		if err != nil || status != http.StatusOK {
			t.Fatalf("status=%d err=%v", status, err)
		}
		if rc != nil {
			rc.Close()
		}
		if staleHash == "" || staleHash == "stale-hash" {
			t.Errorf("SystemKeyHashOut 未回填: %q", staleHash)
		}
		if staleMode != FallbackCommaPaused {
			t.Errorf("SystemFallbackApplied = %v, want FallbackCommaPaused", staleMode)
		}
		if !staleTouched {
			t.Error("CommaTouchedSystem = false, want true")
		}
		if len(captured) != 1 {
			t.Fatalf("captured=%d", len(captured))
		}
		if !strings.Contains(captured[0], "You are a coding agent, running on Foo") {
			t.Errorf("出站 body 未补逗号: %s", captured[0])
		}
	})

	t.Run("无降级时陈旧诊断被重置", func(t *testing.T) {
		var captured []string
		c := fbCaptureClient(&captured)
		c.SanitizeFingerprints.Store(true)
		staleHash := "stale-hash"
		staleMode := FallbackSystemAsUser
		staleTouched := true
		meta := ChatMeta{
			SystemKeyHashOut:      &staleHash,
			SystemFallbackApplied: &staleMode,
			CommaTouchedSystem:    &staleTouched,
		}
		rc, status, _, _, err := c.ChatStreamContextEx(context.Background(), a, []byte(body), "", meta)
		if err != nil || status != http.StatusOK {
			t.Fatalf("status=%d err=%v", status, err)
		}
		if rc != nil {
			rc.Close()
		}
		if staleHash == "stale-hash" || staleHash == "" {
			t.Errorf("SystemKeyHashOut 未按本轮重算: %q", staleHash)
		}
		if staleMode != FallbackNone {
			t.Errorf("SystemFallbackApplied 未重置: %v", staleMode)
		}
		if staleTouched {
			t.Error("CommaTouchedSystem 未重置")
		}
	})

	t.Run("sanitize=false 完全旁路", func(t *testing.T) {
		var captured []string
		c := fbCaptureClient(&captured)
		c.SanitizeFingerprints.Store(false)
		staleHash := "stale-hash"
		staleMode := FallbackCommaPaused
		staleTouched := true
		meta := ChatMeta{
			ForceSystemFallback:   FallbackCommaPaused,
			SystemKeyHashOut:      &staleHash,
			SystemFallbackApplied: &staleMode,
			CommaTouchedSystem:    &staleTouched,
		}
		rc, status, _, _, err := c.ChatStreamContextEx(context.Background(), a, []byte(body), "", meta)
		if err != nil || status != http.StatusOK {
			t.Fatalf("status=%d err=%v", status, err)
		}
		if rc != nil {
			rc.Close()
		}
		if staleHash != "" || staleMode != FallbackNone || staleTouched {
			t.Errorf("脱敏关闭时仍写诊断: hash=%q mode=%v touched=%v", staleHash, staleMode, staleTouched)
		}
		if strings.Contains(captured[0], "agent, running") {
			t.Errorf("脱敏关闭时仍应用降级: %s", captured[0])
		}
	})

	t.Run("force systemAsUser 应用顺序", func(t *testing.T) {
		var captured []string
		c := fbCaptureClient(&captured)
		c.SanitizeFingerprints.Store(true)
		hash := ""
		applied := FallbackNone
		touched := true
		meta := ChatMeta{
			ForceSystemFallback:   FallbackSystemAsUser,
			SystemKeyHashOut:      &hash,
			SystemFallbackApplied: &applied,
			CommaTouchedSystem:    &touched,
		}
		rc, status, _, _, err := c.ChatStreamContextEx(context.Background(), a, []byte(body), "", meta)
		if err != nil || status != http.StatusOK {
			t.Fatalf("status=%d err=%v", status, err)
		}
		if rc != nil {
			rc.Close()
		}
		if applied != FallbackSystemAsUser || hash == "" || touched {
			t.Errorf("diagnostics: applied=%v hash=%q touched=%v", applied, hash, touched)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(captured[0]), &obj); err != nil {
			t.Fatalf("出站 body 非 JSON: %v", err)
		}
		msgs := obj["messages"].([]any)
		if len(msgs) != 2 {
			t.Fatalf("systemAsUser 后消息数=%d: %v", len(msgs), msgs)
		}
		if msgs[0].(map[string]any)["content"] != defaultSystemPrompt {
			t.Errorf("队首不是默认 system: %v", msgs[0])
		}
		if got := msgs[1].(map[string]any)["content"].(string); !strings.HasPrefix(got, "<instructions>\n") {
			t.Errorf("第二条不是 instructions user: %q", got)
		}
	})
}
