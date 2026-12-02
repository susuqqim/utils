// fallback_11128.go 动态 11128 降级核心：按 (realm, system prompt 指纹) 记住
// 哪条请求曾触发通道拦截，并对后续同指纹请求做两种最小改写：
//  1. FallbackCommaPaused —— 身份句 "You are a ... assistant powered by X"
//     中间补一个逗号（逐字审核只认原串）；
//  2. FallbackSystemAsUser —— 上游拒收 system 前置（first message is not system prompt）
//     时的兜底：前导 system 指令包成 user 消息，并在队首补一条默认 system。
//
// 本文件只做纯函数 + 有界缓存，不读写网络与配置；调用方（client/handler）负责编排。
package upstream

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"sync"
)

// SystemFallbackMode 动态降级档位（0 = 不改写）。
type SystemFallbackMode uint8

const (
	FallbackNone SystemFallbackMode = iota
	FallbackCommaPaused
	FallbackSystemAsUser
)

// defaultSystemPrompt 补位用的默认 system（与官方客户端口径一致）。
// 指纹等于它时视为"无有效 system 指令"，不参与缓存与搬运。
const defaultSystemPrompt = "You are a helpful assistant."

// commaPausedRe 身份句补逗号规则（case-insensitive，纯 RE2，无回溯风险）。
// 例：`You are a coding agent powered by X` -> `You are a coding agent, powered by X`。
var commaPausedRe = regexp.MustCompile(`(?i)\b(You are (?:an?|the)\s[^\n.,]{0,60}?\b(?:agent|assistant))\s+(powered by|running on|running in|built on|based on)\b`)

// SystemKeyHash 计算 system/developer 指令的稳定指纹（64 位小写 hex）。
//   - 空指令或等于 defaultSystemPrompt -> ""（调用方据此跳过缓存）；
//   - obj 为 nil / 无 system 消息 -> ""。
func SystemKeyHash(obj map[string]any) string {
	if obj == nil {
		return ""
	}
	messages, _ := obj["messages"].([]any)
	var texts []string
	for _, item := range messages {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		if !isSystemOrDeveloperRole(role) {
			continue
		}
		texts = append(texts, fallbackContentText(m["content"]))
	}
	joined := strings.TrimSpace(strings.Join(texts, "\n"))
	if joined == "" || joined == defaultSystemPrompt {
		return ""
	}
	sum := sha256.Sum256([]byte(joined))
	return hex.EncodeToString(sum[:])
}

// fallbackContentText 取消息 content 的文本：string 原样；text part 拼接。
// 与 extra_fields.messageContentText 的差异：本函数把无 type 的 part 也当文本
// （部分客户端省略 type），且 part 之间用 "\n" 连接以保留分行语义。
func fallbackContentText(c any) string {
	switch v := c.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := m["type"].(string); t != "" && t != "text" {
				continue
			}
			if txt, ok := m["text"].(string); ok {
				parts = append(parts, txt)
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

// CommaPausedOn 就地对 obj 做身份句补逗号。仅触碰 system/developer 与 assistant
// （user/tool 永不改，避免篡改用户内容）；obj 为 nil 时返回 (false, false)。
// touchedSystem 表示 system/developer 的文本被改过（调用方据此写缓存）。
func CommaPausedOn(obj map[string]any) (changed bool, touchedSystem bool) {
	if obj == nil {
		return false, false
	}
	messages, _ := obj["messages"].([]any)
	for _, item := range messages {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		system := isSystemOrDeveloperRole(role)
		assistant := strings.EqualFold(strings.TrimSpace(role), "assistant")
		if !system && !assistant {
			continue
		}
		switch c := m["content"].(type) {
		case string:
			if nc := commaPausedRe.ReplaceAllString(c, "$1, $2"); nc != c {
				m["content"] = nc
				changed = true
				if system {
					touchedSystem = true
				}
			}
		case []any:
			for _, part := range c {
				pm, ok := part.(map[string]any)
				if !ok {
					continue
				}
				if t, _ := pm["type"].(string); t != "" && t != "text" {
					continue
				}
				s, ok := pm["text"].(string)
				if !ok {
					continue
				}
				if ns := commaPausedRe.ReplaceAllString(s, "$1, $2"); ns != s {
					pm["text"] = ns
					changed = true
					if system {
						touchedSystem = true
					}
				}
			}
		}
	}
	return changed, touchedSystem
}

// CanCommaPauseObj 只判定不改写：obj 上 CommaPausedOn 是否会改动至少一条
// system/developer/assistant 消息。obj 为 nil / 无 messages 时 false。
// 分支条件与 CommaPausedOn 逐条对齐（角色集合、content 形状、part type），
// 判定用 ReplaceAllString 的结果比较且不写回，与改写侧口径完全一致。
func CanCommaPauseObj(obj map[string]any) bool {
	if obj == nil {
		return false
	}
	messages, _ := obj["messages"].([]any)
	for _, item := range messages {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		system := isSystemOrDeveloperRole(role)
		assistant := strings.EqualFold(strings.TrimSpace(role), "assistant")
		if !system && !assistant {
			continue
		}
		switch c := m["content"].(type) {
		case string:
			if commaPausedRe.ReplaceAllString(c, "$1, $2") != c {
				return true
			}
		case []any:
			for _, part := range c {
				pm, ok := part.(map[string]any)
				if !ok {
					continue
				}
				if t, _ := pm["type"].(string); t != "" && t != "text" {
					continue
				}
				s, ok := pm["text"].(string)
				if !ok {
					continue
				}
				if commaPausedRe.ReplaceAllString(s, "$1, $2") != s {
					return true
				}
			}
		}
	}
	return false
}

// CanCommaPause 在原始 JSON 字节上安全探测"补逗号是否会生效"。
// null/空对象/非法 JSON/非对象 JSON 一律 false，且不改写 src（解析出的是新 map）。
// 注意：这是**原始入站字节**口径，看不到 sanitize/hideDSH 的改写；需要与出站
// 单 pass 钩子同口径时用 CanCommaPauseObj。
func CanCommaPause(src []byte) bool {
	var obj map[string]any
	if err := json.Unmarshal(src, &obj); err != nil {
		return false
	}
	return CanCommaPauseObj(obj)
}

// SystemAsUserOn 把 system 指令降级为 user 消息（就地修改 obj，但不改原消息 map）：
//  1. 前导连续 system/developer 段合并为一段说明文本；
//  2. 会话中段（rest）的 system/developer 浅拷贝后改 role=user（原地不动原 map）；
//  3. 说明文本非空且非默认时，包成 <instructions> 塞进 rest 的第一条 user 消息
//     （没有 user 就在队首补一条）；
//  4. 始终在队首补一条默认 system（保证上游"首条必须是 system"的结构校验通过）。
//
// 返回 false 表示无需/无法改写（不改动 obj）。
func SystemAsUserOn(obj map[string]any) bool {
	if obj == nil {
		return false
	}
	messages, _ := obj["messages"].([]any)
	if len(messages) == 0 {
		return false
	}
	// 前导 system/developer 连续段。
	leadEnd := 0
	for leadEnd < len(messages) {
		m, ok := messages[leadEnd].(map[string]any)
		if !ok {
			break
		}
		role, _ := m["role"].(string)
		if !isSystemOrDeveloperRole(role) {
			break
		}
		leadEnd++
	}
	// rest 复制一份，避免改动调用方共享的 messages 底层数组。
	rest := make([]any, len(messages)-leadEnd)
	copy(rest, messages[leadEnd:])

	said := ""
	if leadEnd > 0 {
		texts := make([]string, 0, leadEnd)
		for _, item := range messages[:leadEnd] {
			m, _ := item.(map[string]any)
			if m == nil {
				continue
			}
			texts = append(texts, fallbackContentText(m["content"]))
		}
		said = strings.TrimSpace(strings.Join(texts, "\n\n"))
	}

	// 中段 system/developer -> user（浅拷贝，role 是唯一被改的键）。
	converted := false
	for i, item := range rest {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		if !isSystemOrDeveloperRole(role) {
			continue
		}
		clone := shallowCloneMessage(m)
		clone["role"] = "user"
		rest[i] = clone
		converted = true
	}

	moved := said != "" && said != defaultSystemPrompt
	if !moved && !converted {
		return false
	}
	if moved {
		wrapped := "<instructions>\n" + said + "\n</instructions>"
		target := -1
		for i, item := range rest {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role, _ := m["role"].(string)
			if strings.EqualFold(strings.TrimSpace(role), "user") {
				target = i
				break
			}
		}
		switch {
		case target < 0:
			rest = append([]any{map[string]any{"role": "user", "content": wrapped}}, rest...)
		default:
			m, _ := rest[target].(map[string]any)
			clone := shallowCloneMessage(m)
			switch c := m["content"].(type) {
			case string:
				clone["content"] = wrapped + "\n\n" + c
			case []any:
				// 新建切片：不复用旧底层数组，避免与调用方共享 alias。
				parts := make([]any, 0, len(c)+1)
				parts = append(parts, map[string]any{"type": "text", "text": wrapped})
				parts = append(parts, c...)
				clone["content"] = parts
			default:
				clone["content"] = wrapped
			}
			rest[target] = clone
		}
	}
	obj["messages"] = append([]any{map[string]any{"role": "system", "content": defaultSystemPrompt}}, rest...)
	return true
}

// shallowCloneMessage 浅拷贝消息 map（含容量预留），供"只改一个键"的场景使用。
func shallowCloneMessage(m map[string]any) map[string]any {
	clone := make(map[string]any, len(m)+1)
	for k, v := range m {
		clone[k] = v
	}
	return clone
}

// systemFallbackCap 单表上限（comma / refused 各一份）。
const systemFallbackCap = 256

// SystemFallbackStore 线程安全的有界降级缓存。
// 键 = realm + "\x00" + sysHash；空 sysHash 一律不落缓存（无指纹无从复用）。
// 所有方法 nil receiver 安全，单 mutex 保证 -race 下无竞争。
type SystemFallbackStore struct {
	mu       sync.Mutex
	comma    map[string]struct{}
	refused  map[string]struct{}
	commaQ   []string // comma 表的 FIFO 顺序（可能含陈旧键）
	refusedQ []string // refused 表的 FIFO 顺序
}

// NewSystemFallbackStore 构造空缓存。
func NewSystemFallbackStore() *SystemFallbackStore {
	return &SystemFallbackStore{
		comma:   make(map[string]struct{}),
		refused: make(map[string]struct{}),
	}
}

// systemFallbackKey 拼接缓存键（\x00 不可能出现在 realm/hash 中，无歧义）。
func systemFallbackKey(realm, sysHash string) string {
	return realm + "\x00" + sysHash
}

// Mode 查询当前指纹的降级档位：refused（system->user）优先于 comma。
func (s *SystemFallbackStore) Mode(realm, sysHash string) SystemFallbackMode {
	if s == nil || sysHash == "" {
		return FallbackNone
	}
	key := systemFallbackKey(realm, sysHash)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.refused[key]; ok {
		return FallbackSystemAsUser
	}
	if _, ok := s.comma[key]; ok {
		return FallbackCommaPaused
	}
	return FallbackNone
}

// MarkComma 记录"该指纹补逗号已放行"；已在 refused 中则不降级回溯。
func (s *SystemFallbackStore) MarkComma(realm, sysHash string) {
	if s == nil || sysHash == "" {
		return
	}
	key := systemFallbackKey(realm, sysHash)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.comma == nil {
		s.comma = make(map[string]struct{})
	}
	if _, ok := s.refused[key]; ok {
		return
	}
	if _, ok := s.comma[key]; ok {
		return
	}
	s.comma[key] = struct{}{}
	s.commaQ = append(s.commaQ, key)
	trimFallbackTable(s.comma, &s.commaQ)
}

// MarkSystemAsUser 记录"该指纹已升级到 system->user"；成功后从 comma 表移除。
func (s *SystemFallbackStore) MarkSystemAsUser(realm, sysHash string) {
	if s == nil || sysHash == "" {
		return
	}
	key := systemFallbackKey(realm, sysHash)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refused == nil {
		s.refused = make(map[string]struct{})
	}
	if _, ok := s.refused[key]; ok {
		return
	}
	s.refused[key] = struct{}{}
	s.refusedQ = append(s.refusedQ, key)
	delete(s.comma, key) // 升级后 comma 档不再需要；队列里的陈旧项留待修剪
	trimFallbackTable(s.refused, &s.refusedQ)
	trimFallbackTable(s.comma, &s.commaQ)
}

// trimFallbackTable 修剪单表：弹陈旧队头、按 FIFO 淘汰超限项、队列过长时压缩。
// map 是权威来源，队列只提供顺序；压缩保证陈旧项不会让内存无界增长。
func trimFallbackTable(m map[string]struct{}, q *[]string) {
	for len(*q) > 0 {
		if _, ok := m[(*q)[0]]; ok {
			break
		}
		*q = (*q)[1:]
	}
	for len(m) > systemFallbackCap && len(*q) > 0 {
		key := (*q)[0]
		*q = (*q)[1:]
		if _, ok := m[key]; !ok {
			continue
		}
		delete(m, key)
	}
	if len(*q) > 4*systemFallbackCap {
		live := make([]string, 0, len(m))
		for _, key := range *q {
			if _, ok := m[key]; ok {
				live = append(live, key)
			}
		}
		*q = live
	}
}

// IsDynamic11128FallbackCandidate 判定本次失败是否值得走动态 11128 降级。
// 只认 400 + ErrChannelRefused；不做 body 二次嗅探，避免放宽谓词误伤真 400。
func IsDynamic11128FallbackCandidate(status int, kind ErrKind, body string) bool {
	_ = body // 签名保留，按 spec 不参与判定
	return status == http.StatusBadRequest && kind == ErrChannelRefused
}
