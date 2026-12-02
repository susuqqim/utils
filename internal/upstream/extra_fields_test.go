package upstream

// QA-B1 独立测试：P0-3 思考签名（extra_fields）会话级保持。
//
// 覆盖：
//   - MergeExtraFields 一层深度合并 / 深拷贝隔离；
//   - ExtraScope 五元组隔离与空值跳过；
//   - ExtraFieldsStore 锚点优先级、LRU 条目/字节淘汰、索引清理、覆盖写字节计数、
//     单条超限安全跳过、scope 隔离、深拷贝隔离、-race 并发；
//   - InjectIntoObj 回填口径（已有 extra_fields 不覆盖、DeepSeek 占位符覆盖并同步
//     reasoning_content、非 DeepSeek 只写 reasoning）；
//   - ExtraFieldsTap 的 choice 0 过滤、delta/message 双形态、tool id 跨帧去重、
//     无 extra 不入库、Commit 幂等、nil receiver；
//   - IsBadSignatureError 命中/误判（11159 vs 111590、反引号、大小写）；
//   - normalizeNonDeepSeekReasoning 与 DeepSeek backfill 的语义边界；
//   - 出站改写钩子位置（reasoning 归一后、Marshal 前）；
//   - 流式/非流式对客户端的 extra_fields 白名单不变量 + 旁路观测可见性。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"workbuddy2api/internal/auth"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func efUnmarshal(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	return m
}

func efMsg(t *testing.T, obj map[string]any, i int) map[string]any {
	t.Helper()
	msgs, ok := obj["messages"].([]any)
	if !ok || i >= len(msgs) {
		t.Fatalf("messages[%d] missing: %v", i, obj["messages"])
	}
	m, ok := msgs[i].(map[string]any)
	if !ok {
		t.Fatalf("messages[%d] not map: %T", i, msgs[i])
	}
	return m
}

func efSized(extra map[string]any, reasoning string) int {
	raw, _ := json.Marshal(extra)
	return len(raw) + len(reasoning)
}

// efPutSize 复刻 Store.Put 的账本口径：思考文本 + 序列化 extra + 全部索引键长度
// （D2 修复后索引键也计入 totalBytes/maxBytes）。
func efPutSize(scope string, extra map[string]any, toolCallIDs []string, content, reasoning string) int {
	n := efSized(extra, reasoning)
	for _, a := range extraAnchors(toolCallIDs, content, reasoning) {
		n += len(scope + "\n" + a)
	}
	return n
}

// efChunk 构造一个最小 delta chunk。
func efChunk(index int, delta map[string]any) map[string]any {
	return map[string]any{
		"choices": []any{map[string]any{
			"index": float64(index),
			"delta": delta,
		}},
	}
}

// ---------------------------------------------------------------------------
// MergeExtraFields
// ---------------------------------------------------------------------------

func TestMergeExtraFieldsSemantics(t *testing.T) {
	t.Run("incoming 为空返回 prev 深拷贝", func(t *testing.T) {
		prev := map[string]any{"a": map[string]any{"x": "1"}, "b": []any{"k"}}
		out := MergeExtraFields(prev, nil)
		if out["b"].([]any)[0] != "k" {
			t.Fatalf("unexpected merge result: %v", out)
		}
		// 修改返回值不得污染 prev。
		out["a"].(map[string]any)["x"] = "mutated"
		out["b"].([]any)[0] = "mutated"
		if prev["a"].(map[string]any)["x"] != "1" || prev["b"].([]any)[0] != "k" {
			t.Fatalf("MergeExtraFields 未深拷贝 prev: %v", prev)
		}
	})

	t.Run("nil+nil 得到 nil", func(t *testing.T) {
		if got := MergeExtraFields(nil, nil); got != nil {
			t.Fatalf("want nil, got %v", got)
		}
	})

	t.Run("一层 map 合并、非 map 覆盖、只增不删", func(t *testing.T) {
		prev := map[string]any{
			"sig":  map[string]any{"id": "old", "ts": "1"},
			"keep": "yes",
			"scal": "old",
		}
		incoming := map[string]any{
			"sig":  map[string]any{"id": "new"},
			"scal": map[string]any{"now": "map"},
			"add":  float64(1),
		}
		out := MergeExtraFields(prev, incoming)
		sm := out["sig"].(map[string]any)
		if sm["id"] != "new" || sm["ts"] != "1" {
			t.Fatalf("depth-1 merge wrong: %v", sm)
		}
		if out["keep"] != "yes" {
			t.Fatalf("prev-only key lost")
		}
		if _, ok := out["scal"].(map[string]any); !ok {
			t.Fatalf("non-map->map should overwrite, got %T", out["scal"])
		}
		if out["add"] != float64(1) {
			t.Fatalf("new key lost")
		}
		// 深拷贝：修改入参/返回值互不影响。
		incoming["sig"].(map[string]any)["id"] = "after"
		if out["sig"].(map[string]any)["id"] != "new" {
			t.Fatalf("返回值被入参后续修改污染")
		}
		sm["id"] = "ret"
		if prev["sig"].(map[string]any)["id"] != "old" {
			t.Fatalf("prev 被返回值修改污染")
		}
	})
}

// ---------------------------------------------------------------------------
// ExtraScope
// ---------------------------------------------------------------------------

func TestExtraScopeIsolation(t *testing.T) {
	base := ExtraScope("cn", "u1", "", "glm-5.3", "conv")
	if base == "" {
		t.Fatal("base scope should be non-empty")
	}
	if ExtraScope("cn", "u1", "", "glm-5.3", "conv") != base {
		t.Fatal("scope must be deterministic")
	}
	cases := map[string]string{
		"realm":      ExtraScope("global", "u1", "", "glm-5.3", "conv"),
		"uid":        ExtraScope("cn", "u2", "", "glm-5.3", "conv"),
		"enterprise": ExtraScope("cn", "u1", "ent", "glm-5.3", "conv"),
		"model":      ExtraScope("cn", "u1", "", "kimi-k3", "conv"),
		"conv":       ExtraScope("cn", "u1", "", "glm-5.3", "conv2"),
	}
	for name, got := range cases {
		if got == base {
			t.Fatalf("%s 变化未隔离 scope", name)
		}
	}
	if ExtraScope("cn", "u1", "", "", "conv") != "" {
		t.Fatal("空 model 必须返回空 scope")
	}
	if ExtraScope("cn", "u1", "", "glm-5.3", "") != "" {
		t.Fatal("空 convKey 必须返回空 scope")
	}
}

// ---------------------------------------------------------------------------
// ExtraFieldsStore
// ---------------------------------------------------------------------------

func TestStorePutLookupAndAnchors(t *testing.T) {
	s := NewExtraFieldsStore()
	extra := map[string]any{"signature": "SIG-A"}

	// tool_call id 锚点。
	s.Put("sc", extra, []string{"call_a"}, "", "")
	if got, _, ok := s.Lookup("sc", []string{"call_a"}, "", ""); !ok || got["signature"] != "SIG-A" {
		t.Fatalf("tool_call 锚点未命中: %v ok=%v", got, ok)
	}
	// 不同 scope 必须隔离。
	if _, _, ok := s.Lookup("other", []string{"call_a"}, "", ""); ok {
		t.Fatal("跨 scope 不应命中")
	}

	// content 锚点：TrimSpace 前后空白等价。
	s.Put("sc", map[string]any{"signature": "SIG-T"}, nil, "  hello world  ", "")
	if _, _, ok := s.Lookup("sc", nil, "hello world", ""); !ok {
		t.Fatal("content 锚点（TrimSpace）未命中")
	}
	// reasoning 锚点（仅当 content 为空）。
	s.Put("sc", map[string]any{"signature": "SIG-R"}, nil, "", "  think deep  ")
	if _, _, ok := s.Lookup("sc", nil, "", "think deep"); !ok {
		t.Fatal("reasoning 锚点未命中")
	}

	// 锚点优先级：有 tool_call id 时不再使用 content 锚点。
	s.Put("sc", map[string]any{"signature": "SIG-PRI"}, []string{"call_pri"}, "same content", "")
	if _, _, ok := s.Lookup("sc", nil, "same content", ""); ok {
		t.Fatal("tool_call 优先时不应以 content 命中")
	}
	if _, _, ok := s.Lookup("sc", []string{"call_pri"}, "", ""); !ok {
		t.Fatal("tool_call 锚点应命中")
	}

	// 空 scope / 空 extra / 无锚点：不入库。
	s.Put("", extra, []string{"x"}, "", "")
	s.Put("sc", nil, []string{"x"}, "", "")
	s.Put("sc", map[string]any{}, []string{"x"}, "", "")
	s.Put("sc", extra, nil, "   ", "   ")
	if _, _, ok := s.Lookup("sc", []string{"x"}, "", ""); ok {
		t.Fatal("空 scope/extra/锚点不应入库")
	}
	if len(s.index) != 4 { // 上面成功写入的 4 条
		t.Fatalf("unexpected index size: %d", len(s.index))
	}
}

func TestStoreOverwriteAccountingAndIndexCleanup(t *testing.T) {
	s := newExtraFieldsStoreWithLimits(10, 1<<20)

	e1 := map[string]any{"signature": "a"}
	s.Put("sc", e1, []string{"id1"}, "", "")
	size1 := s.totalBytes
	if want := efPutSize("sc", e1, []string{"id1"}, "", ""); size1 != want {
		t.Fatalf("size1=%d want %d（应含索引键长度）", size1, want)
	}

	// 同一锚点覆盖写：旧 entry 必须被完整淘汰，字节数按新值替换而非累加。
	e2 := map[string]any{"signature": strings.Repeat("b", 100)}
	s.Put("sc", e2, []string{"id1"}, "", "")
	size2 := efPutSize("sc", e2, []string{"id1"}, "", "")
	if s.totalBytes != size2 {
		t.Fatalf("覆盖写后 totalBytes=%d want %d（发生漂移）", s.totalBytes, size2)
	}
	if s.lru.Len() != 1 || len(s.index) != 1 {
		t.Fatalf("覆盖写未清理旧 entry: len=%d index=%d", s.lru.Len(), len(s.index))
	}

	// 多变体锚点（并行工具调用）：一个 entry 多索引；任一锚点覆盖写必须把整条旧 entry
	// 及其全部索引清干净，不能留下悬空 index。
	s.Put("sc", map[string]any{"signature": "multi"}, []string{"a", "b"}, "", "")
	if len(s.index) != 3 { // id1 + a + b
		t.Fatalf("multi-anchor index=%d want 3", len(s.index))
	}
	s.Put("sc", map[string]any{"signature": "multi2"}, []string{"b", "c"}, "", "")
	if len(s.index) != 3 { // id1 + b + c
		t.Fatalf("multi-anchor overwrite index=%d want 3", len(s.index))
	}
	if _, _, ok := s.Lookup("sc", []string{"a"}, "", ""); ok {
		t.Fatal("被覆盖的旧锚点 a 仍命中（索引泄漏）")
	}
	if _, _, ok := s.Lookup("sc", []string{"c"}, "", ""); !ok {
		t.Fatal("新锚点 c 未命中")
	}
}

func TestStoreEvictionByTurnsAndBytes(t *testing.T) {
	t.Run("按条目数淘汰最老", func(t *testing.T) {
		s := newExtraFieldsStoreWithLimits(2, 1<<20)
		s.Put("sc", map[string]any{"n": "1"}, []string{"id1"}, "", "")
		s.Put("sc", map[string]any{"n": "2"}, []string{"id2"}, "", "")
		s.Put("sc", map[string]any{"n": "3"}, []string{"id3"}, "", "")
		if s.lru.Len() != 2 {
			t.Fatalf("lru len=%d want 2", s.lru.Len())
		}
		if _, _, ok := s.Lookup("sc", []string{"id1"}, "", ""); ok {
			t.Fatal("最老 id1 应被淘汰")
		}
		if _, _, ok := s.Lookup("sc", []string{"id2"}, "", ""); !ok {
			t.Fatal("id2 应保留")
		}
		if _, _, ok := s.Lookup("sc", []string{"id3"}, "", ""); !ok {
			t.Fatal("id3 应保留")
		}
		// 淘汰必须清 index，不能泄漏。
		if len(s.index) != 2 {
			t.Fatalf("淘汰后 index=%d want 2（索引泄漏）", len(s.index))
		}
	})

	t.Run("Lookup 命中提升 LRU 顺序", func(t *testing.T) {
		s := newExtraFieldsStoreWithLimits(2, 1<<20)
		s.Put("sc", map[string]any{"n": "a"}, []string{"a"}, "", "")
		s.Put("sc", map[string]any{"n": "b"}, []string{"b"}, "", "")
		if _, _, ok := s.Lookup("sc", []string{"a"}, "", ""); !ok {
			t.Fatal("a 应命中")
		}
		s.Put("sc", map[string]any{"n": "c"}, []string{"c"}, "", "")
		if _, _, ok := s.Lookup("sc", []string{"b"}, "", ""); ok {
			t.Fatal("a 提升后，b 应成为最老被淘汰")
		}
		if _, _, ok := s.Lookup("sc", []string{"a"}, "", ""); !ok {
			t.Fatal("a 应保留")
		}
	})

	t.Run("按字节数淘汰且 totalBytes 不越界", func(t *testing.T) {
		e := map[string]any{"signature": strings.Repeat("x", 100)}
		unit := efPutSize("sc", e, []string{"id1"}, "", "")
		s := newExtraFieldsStoreWithLimits(100, unit*2+8)
		s.Put("sc", map[string]any{"signature": strings.Repeat("1", 100)}, []string{"id1"}, "", "")
		s.Put("sc", map[string]any{"signature": strings.Repeat("2", 100)}, []string{"id2"}, "", "")
		s.Put("sc", map[string]any{"signature": strings.Repeat("3", 100)}, []string{"id3"}, "", "")
		if s.totalBytes > s.maxBytes {
			t.Fatalf("totalBytes=%d > maxBytes=%d", s.totalBytes, s.maxBytes)
		}
		if s.totalBytes != unit*2 {
			t.Fatalf("totalBytes=%d want %d（两条例目，含索引键）", s.totalBytes, unit*2)
		}
		if _, _, ok := s.Lookup("sc", []string{"id1"}, "", ""); ok {
			t.Fatal("字节淘汰应优先淘汰最老 id1")
		}
		if _, _, ok := s.Lookup("sc", []string{"id3"}, "", ""); !ok {
			t.Fatal("最新 id3 应保留")
		}
	})

	t.Run("单条超 maxBytes 安全跳过且不清空既有缓存", func(t *testing.T) {
		s := newExtraFieldsStoreWithLimits(10, 64)
		small := map[string]any{"signature": "s"}
		s.Put("sc", small, []string{"small"}, "", "")
		before := s.totalBytes
		if before == 0 {
			t.Fatal("small 未写入")
		}
		big := map[string]any{"signature": strings.Repeat("z", 500)}
		s.Put("sc", big, []string{"big"}, "", "")
		if s.totalBytes != before {
			t.Fatalf("超限条目改变了 totalBytes: %d -> %d", before, s.totalBytes)
		}
		if _, _, ok := s.Lookup("sc", []string{"small"}, "", ""); !ok {
			t.Fatal("超限条目不应清空既有缓存")
		}
		if _, _, ok := s.Lookup("sc", []string{"big"}, "", ""); ok {
			t.Fatal("超限条目不应入库")
		}
	})
}

func TestStoreDeepCopyIsolation(t *testing.T) {
	s := NewExtraFieldsStore()
	in := map[string]any{
		"signature": "SIG",
		"meta":      map[string]any{"parts": []any{"p1", "p2"}},
	}
	s.Put("sc", in, []string{"id"}, "", "")
	// 修改入参不得影响缓存。
	in["signature"] = "MUTATED"
	in["meta"].(map[string]any)["parts"].([]any)[0] = "MUTATED"
	got, _, ok := s.Lookup("sc", []string{"id"}, "", "")
	if !ok {
		t.Fatal("lookup miss")
	}
	if got["signature"] != "SIG" || got["meta"].(map[string]any)["parts"].([]any)[0] != "p1" {
		t.Fatalf("Put 未深拷贝入参: %v", got)
	}
	// 修改返回值不得影响缓存。
	got["signature"] = "MUTATED2"
	got["meta"].(map[string]any)["parts"].([]any)[0] = "MUTATED2"
	again, _, ok := s.Lookup("sc", []string{"id"}, "", "")
	if !ok || again["signature"] != "SIG" || again["meta"].(map[string]any)["parts"].([]any)[0] != "p1" {
		t.Fatalf("Lookup 未深拷贝返回值: %v", again)
	}
}

func TestStoreNilSafety(t *testing.T) {
	var s *ExtraFieldsStore
	s.Put("sc", map[string]any{"a": 1}, []string{"id"}, "", "")
	if _, _, ok := s.Lookup("sc", []string{"id"}, "", ""); ok {
		t.Fatal("nil store 不应命中")
	}
	if n := s.InjectIntoObj(map[string]any{"messages": []any{}}, "sc"); n != 0 {
		t.Fatalf("nil store InjectIntoObj=%d", n)
	}
}

func TestInjectIntoObj(t *testing.T) {
	s := NewExtraFieldsStore()
	scope := "sc"

	t.Run("content 锚点回填且不改写已有 reasoning", func(t *testing.T) {
		s.Put(scope, map[string]any{"signature": "SIG1"}, nil, "answer text", "real reasoning")
		obj := efUnmarshal(t, `{"model":"kimi-k3","messages":[
			{"role":"assistant","content":"answer text","reasoning":"client reasoning"}
		]}`)
		if n := s.InjectIntoObj(obj, scope); n != 1 {
			t.Fatalf("injected=%d want 1", n)
		}
		m := efMsg(t, obj, 0)
		if m["extra_fields"].(map[string]any)["signature"] != "SIG1" {
			t.Fatalf("extra_fields 未注入: %v", m["extra_fields"])
		}
		if m["reasoning"] != "client reasoning" {
			t.Fatalf("已有 reasoning 被覆盖: %v", m["reasoning"])
		}
	})

	t.Run("消息自带非空 extra_fields 不覆盖", func(t *testing.T) {
		obj := efUnmarshal(t, `{"model":"kimi-k3","messages":[
			{"role":"assistant","content":"answer text","extra_fields":{"signature":"CLIENT"}}
		]}`)
		if n := s.InjectIntoObj(obj, scope); n != 0 {
			t.Fatalf("不应注入，n=%d", n)
		}
		if efMsg(t, obj, 0)["extra_fields"].(map[string]any)["signature"] != "CLIENT" {
			t.Fatal("客户端自带 extra_fields 被覆盖")
		}
	})

	t.Run("tool_call id 锚点优先", func(t *testing.T) {
		s.Put(scope, map[string]any{"signature": "SIG-TC"}, []string{"call_9"}, "", "")
		obj := efUnmarshal(t, `{"model":"kimi-k3","messages":[
			{"role":"assistant","content":"","tool_calls":[{"id":"call_9","type":"function","function":{"name":"f","arguments":"{}"}}]}
		]}`)
		if n := s.InjectIntoObj(obj, scope); n != 1 {
			t.Fatalf("injected=%d want 1", n)
		}
		if efMsg(t, obj, 0)["extra_fields"].(map[string]any)["signature"] != "SIG-TC" {
			t.Fatal("tool_call 锚点未命中")
		}
	})

	t.Run("DeepSeek 空格占位被真实 reasoning 覆盖并同步 reasoning_content", func(t *testing.T) {
		s.Put(scope, map[string]any{"signature": "SIG-DS"}, nil, "ds answer", "hidden thought")
		obj := efUnmarshal(t, `{"model":"deepseek-v4.1-flash","messages":[
			{"role":"assistant","content":"ds answer","reasoning":" ","reasoning_content":""}
		]}`)
		if n := s.InjectIntoObj(obj, scope); n != 1 {
			t.Fatalf("injected=%d want 1", n)
		}
		m := efMsg(t, obj, 0)
		if m["reasoning"] != "hidden thought" {
			t.Fatalf("reasoning 占位未覆盖: %v", m["reasoning"])
		}
		if m["reasoning_content"] != "hidden thought" {
			t.Fatalf("reasoning_content 未同步: %v", m["reasoning_content"])
		}
	})

	t.Run("非 DeepSeek 只写 reasoning，不新增 reasoning_content", func(t *testing.T) {
		s.Put(scope, map[string]any{"signature": "SIG-K"}, nil, "k answer", "k thought")
		obj := efUnmarshal(t, `{"model":"kimi-k3","messages":[
			{"role":"assistant","content":"k answer"}
		]}`)
		if n := s.InjectIntoObj(obj, scope); n != 1 {
			t.Fatalf("injected=%d want 1", n)
		}
		m := efMsg(t, obj, 0)
		if m["reasoning"] != "k thought" {
			t.Fatalf("reasoning 未补全: %v", m["reasoning"])
		}
		if _, ok := m["reasoning_content"]; ok {
			t.Fatal("非 DeepSeek 不应写入 reasoning_content")
		}
	})

	t.Run("非 assistant/空 messages/空 scope 跳过", func(t *testing.T) {
		obj := efUnmarshal(t, `{"model":"kimi-k3","messages":[{"role":"user","content":"answer text"}]}`)
		if n := s.InjectIntoObj(obj, scope); n != 0 {
			t.Fatalf("user 消息不应注入, n=%d", n)
		}
		if n := s.InjectIntoObj(map[string]any{"messages": []any{}}, scope); n != 0 {
			t.Fatalf("空 messages n=%d", n)
		}
		if n := s.InjectIntoObj(obj, ""); n != 0 {
			t.Fatalf("空 scope n=%d", n)
		}
	})
}

// TestStoreConcurrent 在 -race 下并发 Put/Lookup/InjectIntoObj，验证无竞态、
// 字节计数与索引规模始终有界。
func TestStoreConcurrent(t *testing.T) {
	s := newExtraFieldsStoreWithLimits(128, 1<<20)
	const workers = 8
	const perWorker = 200
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				id := fmt.Sprintf("w%d-i%d", w, i%32) // 周期性复用同 key，制造覆盖写
				extra := map[string]any{"signature": fmt.Sprintf("%d-%d", w, i)}
				s.Put("scope-shared", extra, []string{id}, "", "")
				s.Lookup("scope-shared", []string{id}, "", "")
				obj := map[string]any{
					"model": "kimi-k3",
					"messages": []any{
						map[string]any{"role": "assistant", "content": "c-" + id},
					},
				}
				s.InjectIntoObj(obj, "scope-shared")
			}
		}(w)
	}
	wg.Wait()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.totalBytes < 0 || s.totalBytes > s.maxBytes {
		t.Fatalf("totalBytes 越界: %d (max %d)", s.totalBytes, s.maxBytes)
	}
	if s.lru.Len() > s.maxTurns {
		t.Fatalf("lru 超限: %d (max %d)", s.lru.Len(), s.maxTurns)
	}
	if len(s.index) != s.lru.Len() {
		t.Fatalf("index/lru 不一致: index=%d lru=%d（索引泄漏）", len(s.index), s.lru.Len())
	}
}

// ---------------------------------------------------------------------------
// ExtraFieldsTap
// ---------------------------------------------------------------------------

func TestExtraFieldsTapBehaviors(t *testing.T) {
	t.Run("nil receiver 安全", func(t *testing.T) {
		var tap *ExtraFieldsTap
		tap.FeedChunk(map[string]any{"choices": []any{}})
		tap.Commit()
	})

	t.Run("choice 0 过滤 + delta/message 双形态 + tool id 跨帧去重", func(t *testing.T) {
		s := NewExtraFieldsStore()
		tap := NewExtraFieldsTap(s, "sc")
		if tap == nil {
			t.Fatal("tap 不应为 nil")
		}
		// choice 1 的 extra 必须被忽略。
		tap.FeedChunk(efChunk(1, map[string]any{"extra_fields": map[string]any{"signature": "WRONG"}, "content": "c1"}))
		// choice 0 delta：正文 + extra + 首个 tool id。
		tap.FeedChunk(efChunk(0, map[string]any{
			"content":      "hello ",
			"extra_fields": map[string]any{"signature": "SIG"},
			"tool_calls": []any{
				map[string]any{"id": "call_1"},
			},
		}))
		// 同一 tool id 重复帧必须去重；第二 id 追加。
		tap.FeedChunk(efChunk(0, map[string]any{
			"tool_calls": []any{
				map[string]any{"id": "call_1"},
				map[string]any{"id": "call_2"},
			},
		}))
		// message 形态（非流式）也要吸收。
		tap.FeedChunk(map[string]any{"choices": []any{map[string]any{
			"index":   float64(0),
			"message": map[string]any{"content": "world", "reasoning_content": "think"},
		}}})
		tap.Commit()
		if tap.toolIDs == nil || len(tap.toolIDs) != 2 {
			t.Fatalf("toolIDs=%v want 2（去重失败）", tap.toolIDs)
		}
		got, reasoning, ok := s.Lookup("sc", []string{"call_1"}, "", "")
		if !ok {
			t.Fatal("tool id 锚点未入库")
		}
		if got["signature"] != "SIG" {
			t.Fatalf("choice 1 污染了签名: %v", got)
		}
		if reasoning != "think" {
			t.Fatalf("reasoning=%q want think", reasoning)
		}
	})

	t.Run("无 extra_fields 不入库", func(t *testing.T) {
		s := NewExtraFieldsStore()
		tap := NewExtraFieldsTap(s, "sc")
		tap.FeedChunk(efChunk(0, map[string]any{"content": "plain"}))
		tap.Commit()
		if len(s.index) != 0 {
			t.Fatalf("无 extra 不应入库, index=%d", len(s.index))
		}
	})

	t.Run("Commit 幂等且不再吸收提交后帧", func(t *testing.T) {
		s := NewExtraFieldsStore()
		tap := NewExtraFieldsTap(s, "sc")
		tap.FeedChunk(efChunk(0, map[string]any{
			"content":      "first",
			"extra_fields": map[string]any{"signature": "FIRST"},
		}))
		tap.Commit()
		if len(s.index) != 1 {
			t.Fatalf("首次 Commit 未入库, index=%d", len(s.index))
		}
		tap.FeedChunk(efChunk(0, map[string]any{
			"content":      "second",
			"extra_fields": map[string]any{"signature": "SECOND"},
		}))
		tap.Commit()
		got, _, ok := s.Lookup("sc", nil, "first", "")
		if !ok || got["signature"] != "FIRST" {
			t.Fatalf("Commit 非幂等: %v ok=%v", got, ok)
		}
		if _, _, ok := s.Lookup("sc", nil, "second", ""); ok {
			t.Fatal("Commit 后仍吸收新帧")
		}
		if len(s.index) != 1 {
			t.Fatalf("重复 Commit 产生多条 entry: %d", len(s.index))
		}
	})

	t.Run("并发 Commit 幂等（-race）", func(t *testing.T) {
		s := NewExtraFieldsStore()
		tap := NewExtraFieldsTap(s, "sc")
		tap.FeedChunk(efChunk(0, map[string]any{
			"content":      "x",
			"extra_fields": map[string]any{"signature": "S"},
		}))
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); tap.Commit() }()
		}
		wg.Wait()
		if len(s.index) != 1 {
			t.Fatalf("并发 Commit 产生多条 entry: %d", len(s.index))
		}
	})

	t.Run("构造器空参返回 nil", func(t *testing.T) {
		if NewExtraFieldsTap(nil, "sc") != nil {
			t.Fatal("nil store 应返回 nil")
		}
		if NewExtraFieldsTap(NewExtraFieldsStore(), "") != nil {
			t.Fatal("空 scope 应返回 nil")
		}
	})
}

// ---------------------------------------------------------------------------
// IsBadSignatureError
// ---------------------------------------------------------------------------

func TestIsBadSignatureError(t *testing.T) {
	yes := []string{
		`{"code":11159}`,
		`{"error":{"code":"11159","message":"x"}}`,
		`{"internal_code":11159}`,
		`{"internal_code":"11159","msg":"bad"}`,
		`{"message":"thinking_signature_invalid"}`,
		`{"message":"THINKING_SIGNATURE_INVALID"}`,
		`block is bound to a different conversation`,
		`invalid signature in thinking`,
		"invalid `signature` in `thinking`",
		"Invalid `Signature` In `Thinking`",
		`{"message":"invalid  signature  in  thinking block"}`,
	}
	for _, body := range yes {
		if !IsBadSignatureError(body) {
			t.Errorf("应命中: %s", body)
		}
	}
	no := []string{
		"",
		`{"code":111590}`,
		`{"internal_code":111590}`,
		`{"message":"signature missing"}`,
		`{"code":11128,"message":"first message is not system prompt"}`,
		`{"code":429}`,
	}
	for _, body := range no {
		if IsBadSignatureError(body) {
			t.Errorf("不应命中: %s", body)
		}
	}
}

// ---------------------------------------------------------------------------
// reasoning 跨模型统一 & 钩子位置
// ---------------------------------------------------------------------------

func TestNormalizeNonDeepSeekReasoning(t *testing.T) {
	t.Run("reasoning_content 迁移到 reasoning 并删除旧键", func(t *testing.T) {
		obj := efUnmarshal(t, `{"model":"kimi-k3","messages":[
			{"role":"assistant","content":"a","reasoning_content":"think"}
		]}`)
		normalizeNonDeepSeekReasoning(obj)
		m := efMsg(t, obj, 0)
		if m["reasoning"] != "think" {
			t.Fatalf("reasoning=%v", m["reasoning"])
		}
		if _, ok := m["reasoning_content"]; ok {
			t.Fatal("reasoning_content 应删除")
		}
	})

	t.Run("reasoning_details text 与 summary 混合", func(t *testing.T) {
		obj := efUnmarshal(t, `{"model":"glm-5.3","messages":[
			{"role":"assistant","content":"a","reasoning_details":[
				{"type":"reasoning.text","text":"A"},
				{"type":"reasoning.summary","summary":"B"},
				{"type":"reasoning.text","text":"C","summary":"ignored"}
			]}
		]}`)
		normalizeNonDeepSeekReasoning(obj)
		m := efMsg(t, obj, 0)
		if m["reasoning"] != "ABC" {
			t.Fatalf("reasoning=%v want ABC", m["reasoning"])
		}
		if _, ok := m["reasoning_details"]; ok {
			t.Fatal("reasoning_details 应删除")
		}
	})

	t.Run("已有非空 reasoning 不被覆盖", func(t *testing.T) {
		obj := efUnmarshal(t, `{"model":"minimax-m3","messages":[
			{"role":"assistant","content":"a","reasoning":"keep","reasoning_content":"new"}
		]}`)
		normalizeNonDeepSeekReasoning(obj)
		m := efMsg(t, obj, 0)
		if m["reasoning"] != "keep" {
			t.Fatalf("已有 reasoning 被覆盖: %v", m["reasoning"])
		}
		if _, ok := m["reasoning_content"]; ok {
			t.Fatal("reasoning_content 应删除")
		}
	})

	t.Run("DeepSeek 完全不动（交给 backfillReasoningContent）", func(t *testing.T) {
		obj := efUnmarshal(t, `{"model":"deepseek-v4.1-flash","messages":[
			{"role":"assistant","content":"a","reasoning_content":"think"}
		]}`)
		before, _ := json.Marshal(obj)
		normalizeNonDeepSeekReasoning(obj)
		after, _ := json.Marshal(obj)
		if string(before) != string(after) {
			t.Fatalf("DeepSeek 请求被改动: %s -> %s", before, after)
		}
	})
}

// TestPrepareHookOrdering 验证钩子在同一往返内、reasoning 归一与 sanitize 之后执行。
func TestPrepareHookOrdering(t *testing.T) {
	src := []byte(`{"model":"kimi-k3","messages":[
		{"role":"assistant","content":"a","reasoning_content":"think"}
	]}`)
	var sawReasoning any = "<unset>"
	var sawRCExists bool
	out := PrepareBodyOptWithEffortsAndExtra(src, false, nil, func(obj map[string]any) {
		m := efMsg(t, obj, 0)
		sawReasoning = m["reasoning"]
		_, sawRCExists = m["reasoning_content"]
		m["extra_fields"] = map[string]any{"signature": "HOOK"}
	})
	if sawReasoning != "think" {
		t.Fatalf("钩子看到的 reasoning=%v want think（reasoning 归一必须先行）", sawReasoning)
	}
	if sawRCExists {
		t.Fatal("钩子执行时 reasoning_content 应已被删除")
	}
	var outObj map[string]any
	if err := json.Unmarshal(out, &outObj); err != nil {
		t.Fatalf("out unmarshal: %v", err)
	}
	if efMsg(t, outObj, 0)["extra_fields"].(map[string]any)["signature"] != "HOOK" {
		t.Fatal("钩子写入的 extra_fields 未体现在出站 body")
	}

	// nil 钩子必须与非 Extra 版本逐字节一致。
	a := PrepareBodyOptWithEfforts(src, false, nil)
	b := PrepareBodyOptWithEffortsAndExtra(src, false, nil, nil)
	if string(a) != string(b) {
		t.Fatalf("nil 钩子改变了出站字节:\n a=%s\n b=%s", a, b)
	}
}

// TestDeepSeekBackfillUnchanged deepseek 双字段语义保持：有推理痕迹时 reasoning 与
// reasoning_content 镜像；无痕迹时占位 " " + 空串。
func TestDeepSeekBackfillUnchanged(t *testing.T) {
	out := PrepareBodyOptWithEfforts([]byte(`{"model":"deepseek-v4.1-flash","messages":[
		{"role":"assistant","content":"a","reasoning_content":"think"}
	]}`), false, nil)
	obj := efUnmarshal(t, string(out))
	m := efMsg(t, obj, 0)
	if m["reasoning"] != "think" || m["reasoning_content"] != "think" {
		t.Fatalf("DeepSeek 双字段镜像丢失: %v", m)
	}

	out2 := PrepareBodyOptWithEfforts([]byte(`{"model":"deepseek-v4.1-flash","messages":[
		{"role":"assistant","content":"a"}
	]}`), false, nil)
	obj2 := efUnmarshal(t, string(out2))
	m2 := efMsg(t, obj2, 0)
	if m2["reasoning"] != " " || m2["reasoning_content"] != "" {
		t.Fatalf("DeepSeek 占位语义变化: reasoning=%#v rc=%#v", m2["reasoning"], m2["reasoning_content"])
	}
}

// ---------------------------------------------------------------------------
// 流式/非流式白名单不变量 + 旁路观测
// ---------------------------------------------------------------------------

const efSSEWithPrivate = "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"kimi-k3\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\",\"extra_fields\":{\"thinking_signature\":\"SIG-SECRET\"}}}]}\n\n" +
	"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"kimi-k3\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
	"data: [DONE]\n\n"

func TestStreamChunkObserverAndWhitelist(t *testing.T) {
	var seen []map[string]any
	rec := httptest.NewRecorder()
	err := StreamContextOpt(context.Background(), rec, strings.NewReader(efSSEWithPrivate), false,
		WithChunkObserver(func(obj map[string]any) { seen = append(seen, obj) }))
	if err != nil {
		t.Fatalf("StreamContextOpt: %v", err)
	}
	body := rec.Body.String()
	if strings.Contains(body, "extra_fields") || strings.Contains(body, "SIG-SECRET") {
		t.Fatalf("extra_fields 泄漏到客户端 SSE: %s", body)
	}
	if len(seen) == 0 {
		t.Fatal("旁路观测未收到原始 chunk")
	}
	first := seen[0]
	delta := first["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
	if delta["extra_fields"].(map[string]any)["thinking_signature"] != "SIG-SECRET" {
		t.Fatalf("原始 chunk 未携带 extra_fields: %v", delta)
	}
}

func TestStreamErrorFrameNotObservedAsChunk(t *testing.T) {
	const sse = "data: {\"error\":{\"code\":6004,\"message\":\"rate limited\"}}\n\ndata: [DONE]\n\n"
	var chunkCalls, errCalls int
	rec := httptest.NewRecorder()
	_ = StreamContextOpt(context.Background(), rec, strings.NewReader(sse), false,
		WithChunkObserver(func(map[string]any) { chunkCalls++ }),
		WithErrorFrameObserver(func(string) { errCalls++ }))
	if chunkCalls != 0 {
		t.Fatalf("error 帧不应交给 chunk observer，收到 %d 次", chunkCalls)
	}
	if errCalls != 1 {
		t.Fatalf("error frame observer calls=%d want 1", errCalls)
	}
}

func TestAggregateChunkObserverAndWhitelist(t *testing.T) {
	var seen []map[string]any
	resp, err := AggregateContextOpt(context.Background(), strings.NewReader(efSSEWithPrivate),
		WithChunkObserver(func(obj map[string]any) { seen = append(seen, obj) }))
	if err != nil {
		t.Fatalf("AggregateContextOpt: %v", err)
	}
	if len(seen) == 0 {
		t.Fatal("非流式旁路观测未收到 chunk")
	}
	raw, _ := json.Marshal(resp)
	if strings.Contains(string(raw), "extra_fields") || strings.Contains(string(raw), "SIG-SECRET") {
		t.Fatalf("extra_fields 泄漏到非流式聚合响应: %s", raw)
	}
}

// TestClientTapWiring 验证 Client 懒初始化与 tap 构造的边界。
func TestClientTapWiring(t *testing.T) {
	c := &Client{}
	if c.ExtraStore() == nil {
		t.Fatal("ExtraStore 应懒初始化")
	}
	if c.ExtraStore() != c.ExtraStore() {
		t.Fatal("ExtraStore 应返回同一实例")
	}
	a := &auth.Auth{UID: "u1", AccessToken: "at"}
	if tap := c.NewExtraFieldsTap(a, "kimi-k3", "conv"); tap == nil {
		t.Fatal("正常参数应返回 tap")
	}
	if tap := c.NewExtraFieldsTap(a, "kimi-k3", ""); tap != nil {
		t.Fatal("空 convKey 应返回 nil")
	}
	if tap := c.NewExtraFieldsTap(a, "", "conv"); tap != nil {
		t.Fatal("空 model 应返回 nil")
	}
	if tap := c.NewExtraFieldsTap(nil, "kimi-k3", "conv"); tap != nil {
		t.Fatal("nil auth 应返回 nil")
	}
}

// ---------------------------------------------------------------------------
// EvictScope（400 自愈主动失效脏签名）
// ---------------------------------------------------------------------------

func TestEvictScope(t *testing.T) {
	s := newExtraFieldsStoreWithLimits(10, 1<<20)
	eA1 := map[string]any{"signature": "a1"}
	eA2 := map[string]any{"signature": "a2"}
	eB := map[string]any{"signature": "b"}
	eC := map[string]any{"signature": "c"}

	s.Put("scopeA", eA1, []string{"a1"}, "", "")
	s.Put("scopeA", eA2, []string{"a2"}, "", "")
	s.Put("scopeB", eB, []string{"b"}, "", "")
	s.Put("scopeC", eC, []string{"c"}, "", "")

	sizeA := efPutSize("scopeA", eA1, []string{"a1"}, "", "") +
		efPutSize("scopeA", eA2, []string{"a2"}, "", "")
	sizeBC := efPutSize("scopeB", eB, []string{"b"}, "", "") +
		efPutSize("scopeC", eC, []string{"c"}, "", "")
	before := s.totalBytes
	if before != sizeA+sizeBC {
		t.Fatalf("前置 totalBytes=%d want %d", before, sizeA+sizeBC)
	}

	if n := s.EvictScope("scopeA"); n != 2 {
		t.Fatalf("EvictScope 删除条数=%d want 2", n)
	}
	if s.totalBytes != sizeBC {
		t.Fatalf("EvictScope 后 totalBytes=%d want %d（字节漂移）", s.totalBytes, sizeBC)
	}
	if s.lru.Len() != 2 {
		t.Fatalf("EvictScope 后 lru.Len=%d want 2", s.lru.Len())
	}
	if len(s.index) != 2 {
		t.Fatalf("EvictScope 后 index=%d want 2（索引泄漏）", len(s.index))
	}
	if _, _, ok := s.Lookup("scopeA", []string{"a1"}, "", ""); ok {
		t.Fatal("scopeA 条目应被清除")
	}
	if _, _, ok := s.Lookup("scopeA", []string{"a2"}, "", ""); ok {
		t.Fatal("scopeA 第二条应被清除")
	}
	// 其他 scope 必须完全不受影响。
	if got, _, ok := s.Lookup("scopeB", []string{"b"}, "", ""); !ok || got["signature"] != "b" {
		t.Fatalf("scopeB 被误删: %v ok=%v", got, ok)
	}
	if got, _, ok := s.Lookup("scopeC", []string{"c"}, "", ""); !ok || got["signature"] != "c" {
		t.Fatalf("scopeC 被误删: %v ok=%v", got, ok)
	}

	// 幂等 / 空 scope / nil store。
	if n := s.EvictScope("scopeA"); n != 0 {
		t.Fatalf("重复 EvictScope=%d want 0", n)
	}
	if n := s.EvictScope(""); n != 0 {
		t.Fatalf("空 scope EvictScope=%d want 0", n)
	}
	var nilStore *ExtraFieldsStore
	if n := nilStore.EvictScope("scopeA"); n != 0 {
		t.Fatalf("nil store EvictScope=%d want 0", n)
	}
	if s.totalBytes != sizeBC {
		t.Fatalf("空/重复调用改变了 totalBytes: %d want %d", s.totalBytes, sizeBC)
	}
}

// TestEvictScopeConcurrent 在 -race 下并发 Put/Lookup/EvictScope，验证字节计数、
// 索引与 LRU 始终自洽，且 EvictScope 不会误删其他 scope。
func TestEvictScopeConcurrent(t *testing.T) {
	s := newExtraFieldsStoreWithLimits(256, 1<<20)
	const workers = 6
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				scope := fmt.Sprintf("scope-%d", i%4)
				id := fmt.Sprintf("id-%d-%d", w, i)
				s.Put(scope, map[string]any{"signature": id}, []string{id}, "", "")
				s.Lookup(scope, []string{id}, "", "")
				if i%17 == 0 {
					s.EvictScope(scope)
				}
			}
		}(w)
	}
	wg.Wait()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.totalBytes < 0 || s.totalBytes > s.maxBytes {
		t.Fatalf("totalBytes 越界: %d (max %d)", s.totalBytes, s.maxBytes)
	}
	if s.lru.Len() > s.maxTurns {
		t.Fatalf("lru 超限: %d", s.lru.Len())
	}
	if len(s.index) != s.lru.Len() {
		t.Fatalf("index/lru 不一致: index=%d lru=%d（索引泄漏）", len(s.index), s.lru.Len())
	}
	for k, el := range s.index {
		e, ok := el.Value.(*extraEntry)
		if !ok || !strings.HasPrefix(k, e.scope+"\n") {
			t.Fatalf("索引键与 entry scope 不一致: key=%q", k)
		}
	}
}

// ---------------------------------------------------------------------------
// mergeAdjacentToolCalls 保留 extra_fields（P2-2）
// ---------------------------------------------------------------------------

func efToolCall(id string) map[string]any {
	return map[string]any{
		"id":       id,
		"type":     "function",
		"function": map[string]any{"name": "lookup", "arguments": "{}"},
	}
}

func TestMergeAdjacentToolCallsPreservesExtraFields(t *testing.T) {
	t.Run("背靠背 tool_calls 合并且一层合并 extra_fields", func(t *testing.T) {
		msgs := []any{
			map[string]any{
				"role": "assistant", "content": "",
				"tool_calls":   []any{efToolCall("c1")},
				"extra_fields": map[string]any{"thinking_signature": "sig1", "shared": map[string]any{"a": "1"}},
			},
			map[string]any{
				"role": "assistant", "content": "",
				"tool_calls":   []any{efToolCall("c2")},
				"extra_fields": map[string]any{"thinking_signature": "sig2", "shared": map[string]any{"b": "2"}},
			},
		}
		out, changed := mergeAdjacentToolCalls(msgs)
		if !changed || len(out) != 1 {
			t.Fatalf("应合并为 1 条, changed=%v len=%d", changed, len(out))
		}
		m := out[0].(map[string]any)
		if tcs := m["tool_calls"].([]any); len(tcs) != 2 {
			t.Fatalf("tool_calls=%d want 2", len(tcs))
		}
		ef, ok := m["extra_fields"].(map[string]any)
		if !ok {
			t.Fatalf("合并丢弃了 extra_fields: %v", m)
		}
		if ef["thinking_signature"] != "sig2" { // 同键后者覆盖（官方一层合并口径）
			t.Fatalf("thinking_signature=%v want sig2", ef["thinking_signature"])
		}
		sh := ef["shared"].(map[string]any)
		if sh["a"] != "1" || sh["b"] != "2" {
			t.Fatalf("shared 未一层合并: %v", sh)
		}
	})

	t.Run("反向形态（正文 assistant 并入前一条 tool_calls）保留 extra_fields", func(t *testing.T) {
		msgs := []any{
			map[string]any{
				"role": "assistant", "content": "",
				"tool_calls": []any{efToolCall("c1")},
			},
			map[string]any{
				"role": "assistant", "content": "done",
				"extra_fields": map[string]any{"thinking_signature": "sig-text"},
			},
		}
		out, changed := mergeAdjacentToolCalls(msgs)
		if !changed || len(out) != 1 {
			t.Fatalf("应合并为 1 条, changed=%v len=%d", changed, len(out))
		}
		m := out[0].(map[string]any)
		if m["content"] != "done" {
			t.Fatalf("正文未并入: %v", m["content"])
		}
		if ef, ok := m["extra_fields"].(map[string]any); !ok || ef["thinking_signature"] != "sig-text" {
			t.Fatalf("正文消息的 extra_fields 丢失: %v", m["extra_fields"])
		}
	})

	t.Run("双方皆无/空 extra_fields 时不引入多余空键", func(t *testing.T) {
		msgs := []any{
			map[string]any{"role": "assistant", "content": "", "tool_calls": []any{efToolCall("c1")}},
			map[string]any{"role": "assistant", "content": "", "tool_calls": []any{efToolCall("c2")}, "extra_fields": map[string]any{}},
		}
		out, changed := mergeAdjacentToolCalls(msgs)
		if !changed || len(out) != 1 {
			t.Fatalf("应合并为 1 条, changed=%v len=%d", changed, len(out))
		}
		if _, ok := out[0].(map[string]any)["extra_fields"]; ok {
			t.Fatal("空 extra_fields 不应被写成键")
		}
	})
}

// ---------------------------------------------------------------------------
// D1：DSML 修复流下旁路观测必须看到修复后的帧，回填锚点才能与客户端回放对齐
// ---------------------------------------------------------------------------

// efUpstreamSSE 把 chunk 对象序列化成 SSE 并补 [DONE]（upstream 包内私有夹具）。
func efUpstreamSSE(chunks ...map[string]any) string {
	var b strings.Builder
	for _, c := range chunks {
		raw, _ := json.Marshal(c)
		b.WriteString("data: ")
		b.Write(raw)
		b.WriteString("\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

// efUpstreamChunk 构造一个最小流式帧（delta 形状）。
func efUpstreamChunk(model string, delta map[string]any, finish any) map[string]any {
	choice := map[string]any{"index": float64(0), "delta": delta}
	if finish != nil {
		choice["finish_reason"] = finish
	}
	return map[string]any{
		"id":      "chatcmpl-d1",
		"object":  "chat.completion.chunk",
		"created": float64(1),
		"model":   model,
		"choices": []any{choice},
	}
}

// efClientToolCall 从网关写给客户端的 SSE 中提取合成 tool_call id 与正文。
func efClientToolCall(t *testing.T, sse string) (id, content string) {
	t.Helper()
	for _, line := range strings.Split(sse, "\n") {
		payload, ok := SSEDataPayload(line)
		if !ok || payload == "[DONE]" {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(payload), &obj) != nil {
			continue
		}
		choices, _ := obj["choices"].([]any)
		for _, ci := range choices {
			c, _ := ci.(map[string]any)
			if c == nil {
				continue
			}
			d, _ := c["delta"].(map[string]any)
			if d == nil {
				continue
			}
			if s, ok := d["content"].(string); ok && s != "" {
				content += s
			}
			if tcs, ok := d["tool_calls"].([]any); ok && len(tcs) > 0 {
				if m, ok := tcs[0].(map[string]any); ok {
					if v, _ := m["id"].(string); v != "" {
						id = v
					}
				}
			}
		}
	}
	return id, content
}

func TestChunkObserverSeesRepairedFramesAnchorsMatch(t *testing.T) {
	const model = "deepseek-v4.1-flash"
	const prefix = "我来执行："
	markup := mkBlock(mkInvoke("exec_command", mkParam("cmd", "pwd")))
	sse := efUpstreamSSE(
		efUpstreamChunk(model, map[string]any{
			"role":              "assistant",
			"content":           prefix + markup,
			"reasoning_content": "think",
			"extra_fields":      map[string]any{"thinking_signature": "SIG-D1"},
		}, nil),
		efUpstreamChunk(model, map[string]any{}, "stop"),
	)

	store := NewExtraFieldsStore()
	tap := NewExtraFieldsTap(store, "sc")
	repair := NewMarkupRepair(map[string]bool{"exec_command": true}, false)

	rec := httptest.NewRecorder()
	if err := StreamContextOpt(context.Background(), rec, strings.NewReader(sse), false,
		WithMarkupRepair(repair), WithChunkObserver(tap.FeedChunk)); err != nil {
		t.Fatalf("StreamContextOpt: %v", err)
	}
	if n := repair.Converted(); n != 1 {
		t.Fatalf("标记修复未还原调用: converted=%d", n)
	}
	client := rec.Body.String()
	if strings.Contains(client, "extra_fields") || strings.Contains(client, "SIG-D1") {
		t.Fatalf("extra_fields 泄漏到客户端 SSE: %s", client)
	}
	if strings.Contains(client, markupPipe) {
		t.Fatalf("客户端仍看到未修复的 DSML 标记: %s", client)
	}

	tap.Commit()

	id, content := efClientToolCall(t, client)
	if id == "" {
		t.Fatalf("客户端未收到合成 tool_call id: %s", client)
	}
	if content != prefix {
		t.Fatalf("客户端正文=%q want %q", content, prefix)
	}

	// 客户端按收到报文回放：修复后的正文 + 合成 tool_call id + 原思考文本。
	obj := map[string]any{"model": model, "messages": []any{
		map[string]any{
			"role": "assistant", "content": content, "reasoning_content": "think",
			"tool_calls": []any{map[string]any{
				"id": id, "type": "function",
				"function": map[string]any{"name": "exec_command", "arguments": "{}"},
			}},
		},
	}}
	if n := store.InjectIntoObj(obj, "sc"); n != 1 {
		t.Fatalf("D1 断链：修复后报文未命中缓存（injected=%d）", n)
	}
	if got := efMsg(t, obj, 0)["extra_fields"].(map[string]any)["thinking_signature"]; got != "SIG-D1" {
		t.Fatalf("回填签名=%v want SIG-D1", got)
	}
}

func TestChunkObserverSeesRepairFlushTail(t *testing.T) {
	const model = "deepseek-v4.1-flash"
	partial := markupOpen[:len(markupOpen)-3] // 未闭合前缀 → repair 暂存、流尾 Flush 回吐
	visible := "hello " + partial
	sse := efUpstreamSSE(
		efUpstreamChunk(model, map[string]any{
			"role":         "assistant",
			"content":      visible,
			"extra_fields": map[string]any{"thinking_signature": "SIG-TAIL"},
		}, nil),
		efUpstreamChunk(model, map[string]any{}, "stop"),
	)

	store := NewExtraFieldsStore()
	tap := NewExtraFieldsTap(store, "sc")
	repair := NewMarkupRepair(map[string]bool{"exec_command": true}, false)

	rec := httptest.NewRecorder()
	if err := StreamContextOpt(context.Background(), rec, strings.NewReader(sse), false,
		WithMarkupRepair(repair), WithChunkObserver(tap.FeedChunk)); err != nil {
		t.Fatalf("StreamContextOpt: %v", err)
	}
	// 客户端 body 是 JSON 编码（< 会被转义），按帧解码后再比对正文。
	if _, got := efClientToolCall(t, rec.Body.String()); got != visible {
		t.Fatalf("流尾回吐正文未透出客户端: got=%q want=%q body=%s", got, visible, rec.Body.String())
	}
	tap.Commit()
	if _, _, ok := store.Lookup("sc", nil, visible, ""); !ok {
		t.Fatal("流尾 Flush 帧未进入旁路锚点（D1 回归）")
	}
}

// TestTapSyncFromResponseReplacesAnchors 覆盖非流式修复后的锚点重算（D1 机制）。
func TestTapSyncFromResponseReplacesAnchors(t *testing.T) {
	store := NewExtraFieldsStore()
	tap := NewExtraFieldsTap(store, "sc")
	rawContent := "prefix" + markupOpen + strings.Repeat("x", 10)
	tap.FeedChunk(efChunk(0, map[string]any{
		"content":      rawContent,
		"extra_fields": map[string]any{"thinking_signature": "SIG-SYNC"},
	}))
	tap.SyncFromResponse(map[string]any{"choices": []any{map[string]any{
		"index": float64(0),
		"message": map[string]any{
			"role":    "assistant",
			"content": "prefix",
			"tool_calls": []any{map[string]any{
				"id": "call_syn", "type": "function",
				"function": map[string]any{"name": "exec_command", "arguments": "{}"},
			}},
		},
	}}})
	tap.Commit()

	got, reasoning, ok := store.Lookup("sc", []string{"call_syn"}, "", "")
	if !ok || got["thinking_signature"] != "SIG-SYNC" {
		t.Fatalf("SyncFromResponse 后合成 id 未命中: %v ok=%v", got, ok)
	}
	if reasoning != "" {
		t.Fatalf("reasoning=%q want empty", reasoning)
	}
	if _, _, ok := store.Lookup("sc", nil, rawContent, ""); ok {
		t.Fatal("修复前正文仍被当作锚点（D1 回归）")
	}
}

// ---------------------------------------------------------------------------
// D2：tap 上限 / overflow 语义 / mergeExtra 就地合并 / Put 计入 keys
// ---------------------------------------------------------------------------

func TestStorePutCountsIndexKeysInSize(t *testing.T) {
	s := newExtraFieldsStoreWithLimits(10, 1<<20)
	extra := map[string]any{"signature": "sig-keys"}
	ids := []string{"call_a", "call_b"}
	s.Put("sc", extra, ids, "", "")
	if want := efPutSize("sc", extra, ids, "", ""); s.totalBytes != want {
		t.Fatalf("totalBytes=%d want %d（索引键必须计入 size）", s.totalBytes, want)
	}
	if len(s.index) != 2 || s.lru.Len() != 1 {
		t.Fatalf("index=%d lru=%d want 2/1", len(s.index), s.lru.Len())
	}

	// 覆盖写：旧 entry（含其两条索引键）应完整替换，账本不漂移。
	extra2 := map[string]any{"signature": "sig-keys-2"}
	s.Put("sc", extra2, ids, "", "")
	if want := efPutSize("sc", extra2, ids, "", ""); s.totalBytes != want {
		t.Fatalf("覆盖写后 totalBytes=%d want %d（漂移）", s.totalBytes, want)
	}

	// 单条 entry 的 key 长度把 size 顶过上限 → 整条跳过，不污染既有缓存。
	longID := strings.Repeat("k", 64)
	tiny := newExtraFieldsStoreWithLimits(10, efPutSize("sc", extra, []string{longID}, "", "")-1)
	tiny.Put("sc", extra, []string{longID}, "", "")
	if tiny.totalBytes != 0 || len(tiny.index) != 0 {
		t.Fatalf("超限 entry（key 长度计入）应跳过: total=%d index=%d", tiny.totalBytes, len(tiny.index))
	}
}

func TestExtraFieldsTapContentOverflowKeepsToolAnchoredSignature(t *testing.T) {
	s := NewExtraFieldsStore()
	tap := NewExtraFieldsTap(s, "sc")
	big := strings.Repeat("c", extraTapMaxTextBytes+1)
	tap.FeedChunk(efChunk(0, map[string]any{
		"content":      big,
		"extra_fields": map[string]any{"thinking_signature": "SIG-OVF"},
		"tool_calls":   []any{map[string]any{"id": "call_ovf"}},
	}))
	if !tap.contentOverflow {
		t.Fatal("contentOverflow 未置位")
	}
	tap.Commit()
	got, _, ok := s.Lookup("sc", []string{"call_ovf"}, "", "")
	if !ok || got["thinking_signature"] != "SIG-OVF" {
		t.Fatalf("正文超限不应误丢有 toolIDs 的签名: %v ok=%v", got, ok)
	}
	if _, _, ok := s.Lookup("sc", nil, big, ""); ok {
		t.Fatal("溢出正文被当作锚点（半截/超长哈希必然错配）")
	}
}

func TestExtraFieldsTapContentOverflowWithoutToolIDsNotStored(t *testing.T) {
	s := NewExtraFieldsStore()
	tap := NewExtraFieldsTap(s, "sc")
	tap.FeedChunk(efChunk(0, map[string]any{
		"content":      strings.Repeat("c", extraTapMaxTextBytes+1),
		"extra_fields": map[string]any{"thinking_signature": "SIG-NOANCHOR"},
	}))
	tap.Commit()
	if len(s.index) != 0 || s.lru.Len() != 0 {
		t.Fatalf("无 toolIDs 且正文溢出时不应入库: index=%d lru=%d", len(s.index), s.lru.Len())
	}
}

func TestExtraFieldsTapReasoningOverflowKeepsToolAnchoredSignature(t *testing.T) {
	s := NewExtraFieldsStore()
	tap := NewExtraFieldsTap(s, "sc")
	tap.FeedChunk(efChunk(0, map[string]any{
		"reasoning_content": strings.Repeat("r", extraTapMaxTextBytes+1),
		"extra_fields":      map[string]any{"thinking_signature": "SIG-R"},
		"tool_calls":        []any{map[string]any{"id": "call_r"}},
	}))
	if !tap.reasoningOverflow {
		t.Fatal("reasoningOverflow 未置位")
	}
	tap.Commit()
	if got, _, ok := s.Lookup("sc", []string{"call_r"}, "", ""); !ok || got["thinking_signature"] != "SIG-R" {
		t.Fatalf("思考超限不应误丢有 toolIDs 的签名: %v ok=%v", got, ok)
	}
}

func TestExtraFieldsTapExtraOverflowByBytesDropsWholeSignature(t *testing.T) {
	s := NewExtraFieldsStore()
	tap := NewExtraFieldsTap(s, "sc")
	// 先收一个可用签名。
	tap.FeedChunk(efChunk(0, map[string]any{
		"extra_fields": map[string]any{"thinking_signature": "SIG-BEFORE"},
		"tool_calls":   []any{map[string]any{"id": "call_before"}},
	}))
	// 再来一帧超大 extra → 整条流放弃入库。
	tap.FeedChunk(efChunk(0, map[string]any{
		"extra_fields": map[string]any{"blob": strings.Repeat("x", extraTapMaxExtraBytes+1)},
	}))
	if !tap.extraOverflow {
		t.Fatal("extraOverflow（字节）未置位")
	}
	tap.Commit()
	if len(s.index) != 0 || s.lru.Len() != 0 {
		t.Fatalf("extraOverflow 不得入库残缺签名: index=%d lru=%d", len(s.index), s.lru.Len())
	}
	if _, _, ok := s.Lookup("sc", []string{"call_before"}, "", ""); ok {
		t.Fatal("溢出前已合并的签名不应被部分入库")
	}
}

func TestExtraFieldsTapExtraOverflowByKeyCountDropsWholeSignature(t *testing.T) {
	s := NewExtraFieldsStore()
	tap := NewExtraFieldsTap(s, "sc")
	first := make(map[string]any, extraTapMaxExtraKeys)
	for i := 0; i < extraTapMaxExtraKeys; i++ {
		first[fmt.Sprintf("k%03d", i)] = "v"
	}
	tap.FeedChunk(efChunk(0, map[string]any{
		"extra_fields": first,
		"tool_calls":   []any{map[string]any{"id": "call_keys"}},
	}))
	if tap.extraOverflow {
		t.Fatal("恰好达到键上限不应溢出")
	}
	tap.FeedChunk(efChunk(0, map[string]any{
		"extra_fields": map[string]any{"one_more": "v"},
	}))
	if !tap.extraOverflow {
		t.Fatal("extraOverflow（键数）未置位")
	}
	tap.Commit()
	if len(s.index) != 0 || s.lru.Len() != 0 {
		t.Fatalf("extraOverflow 不得入库残缺签名: index=%d lru=%d", len(s.index), s.lru.Len())
	}
}

func TestExtraFieldsTapToolIDCap(t *testing.T) {
	s := NewExtraFieldsStore()
	tap := NewExtraFieldsTap(s, "sc")
	tcs := make([]any, 0, extraTapMaxToolIDs+44)
	for i := 0; i < extraTapMaxToolIDs+44; i++ {
		tcs = append(tcs, map[string]any{"id": fmt.Sprintf("call_%04d", i)})
	}
	tap.FeedChunk(efChunk(0, map[string]any{
		"extra_fields": map[string]any{"thinking_signature": "SIG-CAP"},
		"tool_calls":   tcs,
	}))
	if len(tap.toolIDs) != extraTapMaxToolIDs {
		t.Fatalf("toolIDs=%d want %d", len(tap.toolIDs), extraTapMaxToolIDs)
	}
	tap.Commit()
	if len(s.index) != extraTapMaxToolIDs {
		t.Fatalf("index=%d want %d", len(s.index), extraTapMaxToolIDs)
	}
	first := "call_0000"
	lastIncluded := fmt.Sprintf("call_%04d", extraTapMaxToolIDs-1)
	firstExcluded := fmt.Sprintf("call_%04d", extraTapMaxToolIDs)
	if _, _, ok := s.Lookup("sc", []string{first}, "", ""); !ok {
		t.Fatal("首个 id 应命中")
	}
	if _, _, ok := s.Lookup("sc", []string{lastIncluded}, "", ""); !ok {
		t.Fatal("第 256 个 id 应命中")
	}
	if _, _, ok := s.Lookup("sc", []string{firstExcluded}, "", ""); ok {
		t.Fatal("超过上限的 id 不应入库")
	}
}

// TestTapMergeExtraInPlaceSemantics 验证就地合并语义与 MergeExtraFields 等价、
// 且不与入参共享引用（D2 消除 O(n²) 全量拷贝后的正确性守卫）。
func TestTapMergeExtraInPlaceSemantics(t *testing.T) {
	tap := NewExtraFieldsTap(NewExtraFieldsStore(), "sc")
	in1 := map[string]any{
		"sig":  map[string]any{"id": "old", "ts": "1"},
		"keep": "yes",
		"scal": "old",
	}
	in2 := map[string]any{
		"sig":  map[string]any{"id": "new"},
		"scal": map[string]any{"now": "map"},
		"add":  float64(1),
	}
	tap.FeedChunk(efChunk(0, map[string]any{"extra_fields": in1}))
	tap.FeedChunk(efChunk(0, map[string]any{"extra_fields": in2}))

	want := MergeExtraFields(in1, in2)
	if !reflect.DeepEqual(tap.extra, want) {
		t.Fatalf("就地合并语义偏离 MergeExtraFields:\n got=%v\nwant=%v", tap.extra, want)
	}
	if in1["sig"].(map[string]any)["id"] != "old" {
		t.Fatal("mergeExtra 污染了第一帧入参")
	}
	// 入参后续修改不得影响已累积值。
	in2["sig"].(map[string]any)["id"] = "mutated"
	tap.extra["sig"].(map[string]any)["x"] = "local"
	if got := tap.extra["sig"].(map[string]any)["id"]; got != "new" {
		t.Fatalf("累积值被入参修改污染: %v", got)
	}
	if v, ok := in2["sig"].(map[string]any)["x"]; ok && v == "local" {
		t.Fatal("累积 map 与入参共享引用")
	}
}
