// reply_after_tools.go 尾条 tool 之后的空 assistant 桥接（P1-2）。
//
// 背景：会话历史以 role:tool 结尾、其后没有任何 user 回合时，上游以业务码 11153
// （"must end with a user message"）拒绝整条请求。官方客户端在工具结果后总会跟一条
// 用户/助手回合，网关侧的坏历史（客户端只回放了工具结果就发下一轮）没有。
//
// 桥接方式：在最后一条 tool 之后插一条空 assistant，把尾部的 tool -> user* 变成
// tool -> assistant -> user*。空 assistant 不携带内容，不改变语义，只让上游的尾部
// 校验通过。对 (realm, model) 记住学到过的模型，后续请求即可提前桥接、不必先吃一次
// 11153 再重试（store 有界 FIFO，进程内、不落盘）。
package upstream

import (
	"encoding/json"
	"strings"
	"sync"
)

// afterToolsStoreCap 学习集上限。模型维度极小，256 足够且防止长期漂移膨胀。
const afterToolsStoreCap = 256

// msgRole 取消息的 role（非 map 或缺字段一律当空串，走「不是 user」分支）。
func msgRole(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	r, _ := m["role"].(string)
	return r
}

// IsAfterToolsRefusedError 判断上游 400 是否为「尾部缺 user 回合」（11153）。
func IsAfterToolsRefusedError(body string) bool {
	return strings.Contains(strings.ToLower(body), "must end with a user message") || hasBusinessCode(body, "11153")
}

// tailToolIndex 从尾部回退跳过连续 user 消息，返回应被判定角色那条的下标；
// 尾部整段都是 user（或消息为空）时返回 -1。
func tailToolIndex(msgs []any) int {
	i := len(msgs) - 1
	for i >= 0 && msgRole(msgs[i]) == "user" {
		i--
	}
	return i
}

// ReplyAfterToolsOn 就地给 obj["messages"] 插入空 assistant。返回是否发生插入。
// 幂等：插入后尾部回退会停在 assistant（role != user），role 检查失败 -> false。
func ReplyAfterToolsOn(obj map[string]any) bool {
	if obj == nil {
		return false
	}
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return false
	}
	i := tailToolIndex(msgs)
	if i == len(msgs)-1 || i < 0 {
		return false
	}
	if msgRole(msgs[i]) != "tool" {
		return false
	}
	out := make([]any, 0, len(msgs)+1)
	out = append(out, msgs[:i+1]...)
	out = append(out, map[string]any{"role": "assistant", "content": ""})
	out = append(out, msgs[i+1:]...)
	obj["messages"] = out
	return true
}

// CanReplyAfterTools 只判定不改写：tool 后跟零或多个 user 即需要桥接。
// 解析失败（含 JSON null -> nil map）一律 false，绝不 panic。
func CanReplyAfterTools(src []byte) bool {
	var obj map[string]any
	if err := json.Unmarshal(src, &obj); err != nil {
		return false
	}
	return CanReplyAfterToolsObj(obj)
}

// CanReplyAfterToolsObj 只判定不改写：obj["messages"] 尾部是 tool 后跟零或多个
// user 即需要桥接（与 ReplyAfterToolsOn 的尾部分支逐条对齐）。obj 为 nil /
// 无 messages 时 false，绝不修改 obj。
func CanReplyAfterToolsObj(obj map[string]any) bool {
	if obj == nil {
		return false
	}
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return false
	}
	i := tailToolIndex(msgs)
	if i == len(msgs)-1 || i < 0 {
		return false
	}
	return msgRole(msgs[i]) == "tool"
}

// ReplyAfterTools 返回桥接后的请求体；无需桥接或序列化失败时原样返回 src。
func ReplyAfterTools(src []byte) ([]byte, bool) {
	var obj map[string]any
	if err := json.Unmarshal(src, &obj); err != nil {
		return src, false
	}
	if !ReplyAfterToolsOn(obj) {
		return src, false
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return src, false
	}
	return out, true
}

// AfterToolsModelStore 记住需要桥接的 (realm, model)，让后续请求提前桥接。
type AfterToolsModelStore struct {
	mu    sync.Mutex
	set   map[string]struct{}
	order []string
}

// NewAfterToolsModelStore 构造学习集（调用方持有单例即可）。
func NewAfterToolsModelStore() *AfterToolsModelStore {
	return &AfterToolsModelStore{set: make(map[string]struct{})}
}

// afterToolsKey realm 隔离 + 模型名大小写/空白归一，避免同模型多种写法重复学习。
func afterToolsKey(realm, model string) string {
	return realm + "\x00" + strings.ToLower(strings.TrimSpace(model))
}

// Has 报告该 (realm, model) 是否已学过。nil store 与空模型一律 false。
func (s *AfterToolsModelStore) Has(realm, model string) bool {
	if s == nil {
		return false
	}
	if strings.TrimSpace(model) == "" {
		return false
	}
	key := afterToolsKey(realm, model)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.set[key]
	return ok
}

// Add 学习一条；重复学习不刷新 FIFO 顺序（先学的先淘汰）。
func (s *AfterToolsModelStore) Add(realm, model string) {
	if s == nil {
		return
	}
	if strings.TrimSpace(model) == "" {
		return
	}
	key := afterToolsKey(realm, model)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.set[key]; ok {
		return
	}
	s.set[key] = struct{}{}
	s.order = append(s.order, key)
	for len(s.order) > afterToolsStoreCap {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.set, oldest)
	}
}
