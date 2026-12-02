// extra_fields.go 思考签名的会话级保持（P0-3）。
//
// 背景：WorkBuddy 上游对「思考块签名」做严格校验——同一段 thinking 签名绑定的会话/上下文
// 变了，或客户端回放的签名已经失效，上游回 400 BAD_SIGNATURE（11159 /
// thinking_signature_invalid / "block is bound to a different conversation"）。
// 官方客户端把上游下发的 `extra_fields`（含签名材料）随助手消息回传，网关此前只在
// 响应里透传/丢弃它，多轮工具调用时上游拿不到签名 → 400。
//
// 本文件做三件事：
//  1. 从上游响应帧旁路采集 `extra_fields`，按 (realm,uid,企业,模型,会话键) + 消息锚点
//     落进有界 LRU（进程内，64 MiB / 2048 条上限），供后续请求回填；
//  2. 出站前把命中的 extra_fields 注入 assistant 消息（以及思考文本的跨模型补全）；
//  3. 识别 BAD_SIGNATURE 400，供 handler 对同一账号「剥离缓存签名重试一次」自愈。
//
// 安全边界：缓存只存在于本进程内存，键含 uid 与模型（账号/模型隔离），值全部深拷贝
// 进出（与调用方对象完全隔离）；不落盘、不出日志（extra 内容可能含会话语义）。
package upstream

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
)

const (
	// extraMaxTurns LRU 最大条目数（一次助手回合 ≈ 一条 entry）。
	extraMaxTurns = 2048
	// extraMaxBytes LRU 总字节上限（按 reasoning + 序列化 extra + 索引键估算），64 MiB。
	extraMaxBytes = 64 << 20

	// extraTapMaxTextBytes 单流内正文/思考缓冲各自的上限（4 MiB）。超过即停止追加，
	// 且不再用该文本做锚点（半截哈希与下轮客户端回放必然错配）。
	extraTapMaxTextBytes = 4 << 20
	// extraTapMaxToolIDs 单流采集的 tool_call id 上限。
	extraTapMaxToolIDs = 256
	// extraTapMaxExtraKeys 单流 extra 顶层键数上限。
	extraTapMaxExtraKeys = 256
	// extraTapMaxExtraBytes 单流 extra 的 JSON 估算字节上限（8 MiB）；超过放弃入库。
	extraTapMaxExtraBytes = 8 << 20
)

// sha256Hex32 返回 s 的 sha256 hex 前 32 字符（128 bit，碰撞概率对进程内会话键足够低）。
func sha256Hex32(s string) string {
	sum := sha256.Sum256([]byte(s))
	h := hex.EncodeToString(sum[:])
	if len(h) > 32 {
		return h[:32]
	}
	return h
}

// cloneJSONValue 深拷贝 JSON 友好的值：map/list 递归复制，标量原样返回。
func cloneJSONValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return cloneJSONMap(t)
	case []any:
		out := make([]any, len(t))
		for i := range t {
			out[i] = cloneJSONValue(t[i])
		}
		return out
	default:
		return v
	}
}

// cloneJSONMap 深拷贝 map；nil 透传 nil（出站前据此判空）。
func cloneJSONMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneJSONValue(v)
	}
	return out
}

// MergeExtraFields 与 WorkBuddy 官方客户端同口径的一层深度合并：
// 仅当 prev[k] 与 incoming[k] 都是 map[string]any 时浅合并子键，其余类型 incoming 直接覆盖。
// incoming 为空 → prev 的深拷贝；合并结果为空 → nil。
func MergeExtraFields(prev, incoming map[string]any) map[string]any {
	if len(incoming) == 0 {
		return cloneJSONMap(prev)
	}
	out := cloneJSONMap(prev)
	if out == nil {
		out = make(map[string]any, len(incoming))
	}
	for k, iv := range incoming {
		pm, okPrev := out[k].(map[string]any)
		im, okIn := iv.(map[string]any)
		if okPrev && okIn {
			merged := cloneJSONMap(pm)
			if merged == nil {
				merged = make(map[string]any, len(im))
			}
			for ik, ivv := range im {
				merged[ik] = cloneJSONValue(ivv)
			}
			out[k] = merged
			continue
		}
		out[k] = cloneJSONValue(iv)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ExtraScope 计算 extra_fields 缓存的作用域键：realm/账号/企业/模型/会话五元组的
// sha256 前 32 位。model 或 convKey 为空 → ""（调用方据此跳过缓存，绝不跨会话串用）。
func ExtraScope(realm, uid, enterpriseID, model, convKey string) string {
	if model == "" || convKey == "" {
		return ""
	}
	return sha256Hex32("extra|" + realm + "|" + uid + "|" + enterpriseID + "|" + model + "|" + convKey)
}

// extraAnchors 返回一条助手消息的锚点列表，按以下优先级择一（不混用）：
//  1. 去重后的非空 tool_call id → "c:<id>"（并行工具调用的一次回合天然共享同组签名）；
//  2. 无 tool_call 时正文指纹 → "t:<hash>"；
//  3. 正文也为空时思考文本指纹 → "r:<hash>"。
//
// 返回 nil 表示该消息无可用锚点（空回合，跳过缓存）。
func extraAnchors(toolCallIDs []string, content, reasoning string) []string {
	seen := make(map[string]struct{}, len(toolCallIDs))
	out := make([]string, 0, len(toolCallIDs))
	for _, id := range toolCallIDs {
		if id == "" {
			continue
		}
		key := "c:" + id
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	if len(out) > 0 {
		return out
	}
	if t := strings.TrimSpace(content); t != "" {
		return []string{"t:" + sha256Hex32("extra-text|"+t)}
	}
	if t := strings.TrimSpace(reasoning); t != "" {
		return []string{"r:" + sha256Hex32("extra-reasoning|"+t)}
	}
	return nil
}

// extraEntry LRU 中的一条助手回合记录。
type extraEntry struct {
	id        uint64
	scope     string // 作用域键（EvictScope 按它整批失效）
	extra     map[string]any
	reasoning string
	size      int
	keys      []string // 索引键 = scope + "\n" + anchor
}

// ExtraFieldsStore 进程内有界 LRU：存储上游下发的 extra_fields（思考签名材料）与
// 对应回合的思考文本，供后续请求按锚点回填。
//
// 并发安全：所有读写持 mu；取出的 extra 一律深拷贝（调用方可自由改写）。
// 同一账号+模型+会话的多个 tool_call id 共享同一条 entry（多索引指向同一 list 元素）。
type ExtraFieldsStore struct {
	mu         sync.Mutex
	maxTurns   int
	maxBytes   int
	totalBytes int
	lru        *list.List // front = 最老，back = 最新
	index      map[string]*list.Element
	nextID     uint64
}

// NewExtraFieldsStore 生产默认上限（2048 条 / 64 MiB）。
func NewExtraFieldsStore() *ExtraFieldsStore {
	return newExtraFieldsStoreWithLimits(extraMaxTurns, extraMaxBytes)
}

// newExtraFieldsStoreWithLimits 可指定上限（测试用）。
func newExtraFieldsStoreWithLimits(maxTurns, maxBytes int) *ExtraFieldsStore {
	if maxTurns <= 0 {
		maxTurns = extraMaxTurns
	}
	if maxBytes <= 0 {
		maxBytes = extraMaxBytes
	}
	return &ExtraFieldsStore{
		maxTurns: maxTurns,
		maxBytes: maxBytes,
		lru:      list.New(),
		index:    make(map[string]*list.Element),
	}
}

// evictLocked 移除一个 list 元素并清理其所有索引键与字节计数。调用方持锁。
func (s *ExtraFieldsStore) evictLocked(el *list.Element) {
	e, ok := el.Value.(*extraEntry)
	if !ok {
		return
	}
	s.lru.Remove(el)
	for _, k := range e.keys {
		if cur, ok := s.index[k]; ok && cur == el {
			delete(s.index, k)
		}
	}
	s.totalBytes -= e.size
	if s.totalBytes < 0 {
		s.totalBytes = 0
	}
}

// Put 记录一次助手回合的 extra_fields 与思考文本。
//
// scope 为空 / extra 为空 / 无锚点 / 单条超上限 → 直接跳过（不缓存）。
// 任一锚点已有旧 entry 时先完整淘汰旧 entry（同一锚点只保留最新签名）。
func (s *ExtraFieldsStore) Put(scope string, extra map[string]any, toolCallIDs []string, content, reasoning string) {
	if s == nil || scope == "" || len(extra) == 0 {
		return
	}
	anchors := extraAnchors(toolCallIDs, content, reasoning)
	if len(anchors) == 0 {
		return
	}
	// 估算内存账本：思考文本 + 序列化 extra + 全部索引键（索引同样是常驻开销，
	// 必须计入 totalBytes，否则 64 MiB 上限覆盖不到索引部分）。
	size := len(reasoning)
	if raw, err := json.Marshal(extra); err == nil {
		size += len(raw)
	} else {
		return
	}
	keys := make([]string, len(anchors))
	for i, a := range anchors {
		keys[i] = scope + "\n" + a
		size += len(keys[i])
	}
	if size > s.maxBytes {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// 旧 entry 命中任一锚点：同一消息的新签名覆盖旧签名。
	for _, k := range keys {
		if el, ok := s.index[k]; ok {
			s.evictLocked(el)
		}
	}

	s.nextID++
	e := &extraEntry{
		id:        s.nextID,
		scope:     scope,
		extra:     cloneJSONMap(extra),
		reasoning: reasoning,
		size:      size,
		keys:      keys,
	}
	el := s.lru.PushBack(e)
	for _, k := range keys {
		s.index[k] = el
	}
	s.totalBytes += size

	for (s.maxTurns > 0 && s.lru.Len() > s.maxTurns) || (s.maxBytes > 0 && s.totalBytes > s.maxBytes) {
		front := s.lru.Front()
		if front == nil {
			break
		}
		s.evictLocked(front)
	}
}

// Lookup 按锚点依次查缓存；首个命中即把 entry 提到 LRU 队尾并返回深拷贝。
func (s *ExtraFieldsStore) Lookup(scope string, toolCallIDs []string, content, reasoning string) (map[string]any, string, bool) {
	if s == nil || scope == "" {
		return nil, "", false
	}
	anchors := extraAnchors(toolCallIDs, content, reasoning)
	if len(anchors) == 0 {
		return nil, "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range anchors {
		el, ok := s.index[scope+"\n"+a]
		if !ok {
			continue
		}
		e, ok := el.Value.(*extraEntry)
		if !ok {
			continue
		}
		s.lru.MoveToBack(el)
		return cloneJSONMap(e.extra), e.reasoning, true
	}
	return nil, "", false
}

// EvictScope 删除属于 scope 的全部 entry（某会话+账号+模型的全部缓存签名），
// 返回删除条数。400 BAD_SIGNATURE 自愈时调用：签名已被上游判死，留在 LRU 里
// 只会在下一轮请求被再次注入、白付一次 400 往返。
func (s *ExtraFieldsStore) EvictScope(scope string) int {
	if s == nil || scope == "" {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := 0
	for el := s.lru.Front(); el != nil; {
		next := el.Next() // 先取后继：evictLocked 会摘除当前元素
		if e, ok := el.Value.(*extraEntry); ok && e.scope == scope {
			s.evictLocked(el)
			removed++
		}
		el = next
	}
	return removed
}

// InjectIntoObj 把缓存的 extra_fields 回填到出站请求体的 assistant 消息上，返回回填条数。
//
// 逐条 assistant 消息：
//   - 已自带非空 extra_fields → 跳过（客户端显式值优先，不覆盖）；
//   - 提取 tool_calls[].id、正文文本、思考文本 → Lookup；
//   - 命中则写 msg["extra_fields"]；若消息 reasoning 缺失/为空（含 DeepSeek 回填的
//     单空格占位），用缓存中的真实思考文本补上；DeepSeek 同时同步 reasoning_content。
func (s *ExtraFieldsStore) InjectIntoObj(obj map[string]any, scope string) int {
	if s == nil || scope == "" || obj == nil {
		return 0
	}
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return 0
	}
	model, _ := obj["model"].(string)
	deepseek := isDeepSeekModel(model)
	injected := 0
	for _, mm := range msgs {
		msg, ok := mm.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := msg["role"].(string); role != "assistant" {
			continue
		}
		if ef, ok := msg["extra_fields"].(map[string]any); ok && len(ef) > 0 {
			continue
		}
		ids := messageToolCallIDs(msg)
		content := messageContentText(msg["content"])
		reasoning := messageReasoningText(msg)
		extra, reasoningText, hit := s.Lookup(scope, ids, content, reasoning)
		if !hit {
			continue
		}
		msg["extra_fields"] = extra
		injected++
		// 思考文本补全：reasoning 缺失/空/仅空白占位（DeepSeek 回填 " "）→ 用真实文本覆盖。
		cur, _ := msg["reasoning"].(string)
		if strings.TrimSpace(cur) == "" && reasoningText != "" {
			msg["reasoning"] = reasoningText
			if deepseek {
				if rc, _ := msg["reasoning_content"].(string); strings.TrimSpace(rc) == "" {
					msg["reasoning_content"] = reasoningText
				}
			}
		}
	}
	return injected
}

// messageToolCallIDs 提取消息 tool_calls[].id（非空 string，保序）。
func messageToolCallIDs(msg map[string]any) []string {
	tcs, ok := msg["tool_calls"].([]any)
	if !ok {
		return nil
	}
	var ids []string
	for _, tc := range tcs {
		m, ok := tc.(map[string]any)
		if !ok {
			continue
		}
		if id, _ := m["id"].(string); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// messageContentText 把消息 content 归一成文本：string 原样；text part 数组拼接 text；
// 其余形态返回 ""（图片等非文本内容不参与锚点）。
func messageContentText(c any) string {
	switch v := c.(type) {
	case string:
		return v
	case []any:
		var b strings.Builder
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := m["type"].(string); t != "text" {
				continue
			}
			if txt, ok := m["text"].(string); ok && txt != "" {
				b.WriteString(txt)
			}
		}
		return b.String()
	default:
		return ""
	}
}

// messageReasoningText 取消息的思考文本：reasoning 优先，其次 reasoning_content。
func messageReasoningText(msg map[string]any) string {
	if s, ok := msg["reasoning"].(string); ok && s != "" {
		return s
	}
	if s, ok := msg["reasoning_content"].(string); ok {
		return s
	}
	return ""
}

// ExtraFieldsTap 单条上游流的旁路采集器：累计 delta/message 里的 extra_fields、
// 正文、思考文本与 tool_call id，流正常结束后一次写入 store。
//
// nil 安全：store 为空或 scope 为空时构造函数返回 nil，所有方法对 nil receiver 空操作
// （调用方无需判空即可挂到 StreamOption 上）。
type ExtraFieldsTap struct {
	mu    sync.Mutex
	store *ExtraFieldsStore
	scope string
	extra map[string]any
	// extraBytes extra 的粗略 JSON 增量估算（上限 extraTapMaxExtraBytes）。
	extraBytes int
	content    strings.Builder
	reasoning  strings.Builder
	toolIDs    []string
	seenIDs    map[string]struct{}
	committed  bool

	// 溢出守卫（见 D2）：达到硬上限后停止继续累积，避免恶意/异常长流爆内存。
	contentOverflow   bool // 正文超过 extraTapMaxTextBytes（不再用正文做锚点）
	reasoningOverflow bool // 思考文本超过 extraTapMaxTextBytes（不再用思考做锚点）
	extraOverflow     bool // extra 键数/字节数超限 → Commit 时放弃入库
}

// NewExtraFieldsTap 构造采集器；store 为空或 scope 为空返回 nil（禁用旁路采集）。
func NewExtraFieldsTap(store *ExtraFieldsStore, scope string) *ExtraFieldsTap {
	if store == nil || scope == "" {
		return nil
	}
	return &ExtraFieldsTap{
		store:   store,
		scope:   scope,
		seenIDs: make(map[string]struct{}),
	}
}

// FeedChunk 旁路吸收一个上游原始 chunk 对象。只处理 choice index 0
// （缺失或 0）：单会话单回复流；n>1 的额外 choice 不参与签名缓存。
//
// 轻量互斥：即使单流单 goroutine 写入，也保证 -race 下与非流式聚合的读取无竞争。
func (t *ExtraFieldsTap) FeedChunk(obj map[string]any) {
	if t == nil || obj == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.committed {
		return
	}
	choices, ok := obj["choices"].([]any)
	if !ok {
		return
	}
	for _, ci := range choices {
		c, ok := ci.(map[string]any)
		if !ok {
			continue
		}
		if idx, ok := c["index"].(float64); ok && idx != 0 {
			continue
		}
		t.feedMessage(c["delta"])
		t.feedMessage(c["message"])
	}
}

// feedMessage 吸收 delta 或 message 形状的片段（调用方持锁）。
func (t *ExtraFieldsTap) feedMessage(raw any) {
	d, ok := raw.(map[string]any)
	if !ok {
		return
	}
	if ef, ok := d["extra_fields"].(map[string]any); ok && len(ef) > 0 {
		t.mergeExtra(ef)
	}
	if !t.contentOverflow {
		if s, ok := d["content"].(string); ok && s != "" {
			if t.content.Len()+len(s) > extraTapMaxTextBytes {
				// 超限后停止追加：半截正文的哈希与下轮客户端回放对不上，
				// 用截断文本做锚点只会永久错配；有 tool_call id 时仍可正常入库。
				t.contentOverflow = true
			} else {
				t.content.WriteString(s)
			}
		}
	}
	if !t.reasoningOverflow {
		var s string
		if v, ok := d["reasoning_content"].(string); ok && v != "" {
			s = v
		} else if v, ok := d["reasoning"].(string); ok && v != "" {
			s = v
		} else if v, ok := d["thought"].(string); ok && v != "" {
			s = v
		}
		if s != "" {
			if t.reasoning.Len()+len(s) > extraTapMaxTextBytes {
				t.reasoningOverflow = true
			} else {
				t.reasoning.WriteString(s)
			}
		}
	}
	if tcs, ok := d["tool_calls"].([]any); ok {
		for _, tc := range tcs {
			m, ok := tc.(map[string]any)
			if !ok {
				continue
			}
			id, _ := m["id"].(string)
			if id == "" {
				continue
			}
			if _, dup := t.seenIDs[id]; dup {
				continue
			}
			if len(t.toolIDs) >= extraTapMaxToolIDs {
				continue // 数量封顶后不再登记新 id（已有 id 的签名仍可用）
			}
			t.seenIDs[id] = struct{}{}
			t.toolIDs = append(t.toolIDs, id)
		}
	}
}

// mergeExtra 就地一层合并 incoming 到 t.extra：只深拷贝**新来的**分支值，
// 不对已累积的 t.extra 全量深拷贝 —— 消除 FeedChunk 每帧 O(n) 拷贝的 O(n²) 放大。
// 合并语义与导出纯函数 MergeExtraFields 一致（后者保持深拷贝且不改动入参）。
//
// 键数 / 字节数达到硬上限 → 置 extraOverflow 并停止后续合并（Commit 时放弃入库）。
func (t *ExtraFieldsTap) mergeExtra(incoming map[string]any) {
	if t.extraOverflow || len(incoming) == 0 {
		return
	}
	raw, err := json.Marshal(incoming)
	if err != nil {
		return
	}
	if t.extraBytes+len(raw) > extraTapMaxExtraBytes {
		t.extraOverflow = true
		return
	}
	if t.extra == nil {
		t.extra = make(map[string]any, len(incoming))
	}
	added := 0
	for k := range incoming {
		if _, exists := t.extra[k]; !exists {
			added++
		}
	}
	if len(t.extra)+added > extraTapMaxExtraKeys {
		t.extraOverflow = true
		return
	}
	for k, iv := range incoming {
		if im, ok := iv.(map[string]any); ok {
			if pm, ok2 := t.extra[k].(map[string]any); ok2 {
				for ik, ivv := range im {
					pm[ik] = cloneJSONValue(ivv)
				}
				continue
			}
		}
		t.extra[k] = cloneJSONValue(iv)
	}
	t.extraBytes += len(raw)
}

// SyncFromResponse 用**聚合且修复后**的最终响应覆盖 tap 中的 content 与 toolIDs。
//
// 非流式路径的 DSML 原生工具调用修复发生在聚合之后（RepairAggregatedResponse），
// 客户端最终看到的是修复后的正文与合成 tool_call id；若沿用修复前采集的锚点，
// 下一轮回填永远命不中（D1）。因此修复实际还原了调用时以最终响应为准重算锚点。
// 只覆盖 content/toolIDs，先前采集的 extra（签名材料）与 reasoning 完整保留。
// nil 安全；已 Commit 后为无操作（保证幂等）。
func (t *ExtraFieldsTap) SyncFromResponse(resp map[string]any) {
	if t == nil || resp == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.committed {
		return
	}
	choices, ok := resp["choices"].([]any)
	if !ok || len(choices) == 0 {
		return
	}
	var msg map[string]any
	for _, ci := range choices {
		c, ok := ci.(map[string]any)
		if !ok {
			continue
		}
		idx := 0
		if v, ok := c["index"].(float64); ok {
			idx = int(v)
		}
		if idx != 0 {
			continue
		}
		if m, ok := c["message"].(map[string]any); ok {
			msg = m
		}
		break
	}
	if msg == nil {
		if c, ok := choices[0].(map[string]any); ok {
			msg, _ = c["message"].(map[string]any)
		}
	}
	if msg == nil {
		return
	}
	// 正文：以最终响应替换（修复后正文已剥离 DSML 标记）。
	t.content.Reset()
	t.contentOverflow = false
	if s, ok := msg["content"].(string); ok && s != "" {
		if len(s) > extraTapMaxTextBytes {
			t.contentOverflow = true
		} else {
			t.content.WriteString(s)
		}
	}
	// tool_call id：以最终响应替换（合成 id 才是客户端回放里的 id）。
	t.toolIDs = nil
	t.seenIDs = make(map[string]struct{})
	if tcs, ok := msg["tool_calls"].([]any); ok {
		for _, tc := range tcs {
			m, ok := tc.(map[string]any)
			if !ok {
				continue
			}
			id, _ := m["id"].(string)
			if id == "" {
				continue
			}
			if _, dup := t.seenIDs[id]; dup {
				continue
			}
			if len(t.toolIDs) >= extraTapMaxToolIDs {
				break
			}
			t.seenIDs[id] = struct{}{}
			t.toolIDs = append(t.toolIDs, id)
		}
	}
}

// Commit 把累计结果写入 store。幂等：重复调用只生效一次；无 extra 不写入。
// extra 超限（extraOverflow）时放弃入库（宁可不缓存，也不让恶意大签名常驻内存）；
// 正文/思考溢出时不拿截断文本做锚点（半截哈希与下轮回放必然错配）。
func (t *ExtraFieldsTap) Commit() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.committed {
		return
	}
	t.committed = true
	if t.extraOverflow || len(t.extra) == 0 {
		return
	}
	content := t.content.String()
	reasoning := t.reasoning.String()
	if t.contentOverflow {
		content = ""
	}
	if t.reasoningOverflow {
		reasoning = ""
	}
	t.store.Put(t.scope, t.extra, t.toolIDs, content, reasoning)
}

// badSignatureThinkingRe 匹配 "invalid [\`]signature[\`] in [\`]thinking"（大小写不敏感，
// 反引号可有可无——上游文案会把字段名包进反引号）。
var badSignatureThinkingRe = regexp.MustCompile("(?i)invalid\\s+`?signature`?\\s+in\\s+`?thinking")

// internalCode11159Re 匹配 internal_code 字段值为 11159（整码：后面不能再跟数字，
// 避免 111590 被误判）。
var internalCode11159Re = regexp.MustCompile(`"internal_code"\s*[:=]\s*"?11159(?:[^0-9]|$)`)

// IsBadSignatureError 判断上游 400 响应体是否为「思考签名失效/不匹配」
// （可自愈：剥离缓存签名后同号重试）。
//
// 命中任一条件（不区分大小写）：
//   - thinking_signature_invalid
//   - block is bound to a different conversation
//   - invalid <signature> in <thinking>（可选反引号）
//   - 业务码 11159（code / internal_code 整码匹配）
func IsBadSignatureError(body string) bool {
	if body == "" {
		return false
	}
	lower := strings.ToLower(body)
	if strings.Contains(lower, "thinking_signature_invalid") {
		return true
	}
	if strings.Contains(lower, "block is bound to a different conversation") {
		return true
	}
	if badSignatureThinkingRe.MatchString(body) {
		return true
	}
	if hasBusinessCode(body, "11159") {
		return true
	}
	if internalCode11159Re.MatchString(body) {
		return true
	}
	return false
}
