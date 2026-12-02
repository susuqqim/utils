package server

// QA-B1 独立端到端测试：P0-3 思考签名（extra_fields）采集、回填与 400 自愈。
//
// 覆盖：
//   - 两轮流式 / 非流式：第一轮从上游 SSE 采集 extra_fields，第二轮出站回填；
//   - tool_call_id 锚点回填；
//   - 400 + 11159 自愈：剥离缓存签名、同号重试一次、不罚号/不冷却/不记失败；
//   - 无签名重试后仍 400：不死循环，正常进入错误归类；
//   - 单账号池 / MaxRotate=1 边界：必须真正拿到一次同号无签名重试；
//   - 换号重试（A 429 → B）：B 的出站 body 绝不携带 A 号作用域下的签名；
//   - 流内 error 帧 / 非流式聚合解析失败 / 客户端取消：绝不 Commit 残缺签名。

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/session"
	"workbuddy2api/internal/upstream"
)

// ---------------------------------------------------------------------------
// fake upstream：记录每次出站 body / 账号，并可控返回
// ---------------------------------------------------------------------------

type efCall struct {
	auth string
	body string
}

type efRecorder struct {
	mu    sync.Mutex
	calls []efCall
}

func (r *efRecorder) append(authz, body string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	idx := len(r.calls)
	r.calls = append(r.calls, efCall{auth: authz, body: body})
	return idx
}

func (r *efRecorder) snapshot() []efCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]efCall, len(r.calls))
	copy(out, r.calls)
	return out
}

// newEFUpstream 构造按 (调用序号, Authorization, 出站 body) 决定响应的 fake Client。
func newEFUpstream(rec *efRecorder, respond func(idx int, authz, body string) (status int, respBody string)) *upstream.Client {
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			idx := rec.append(r.Header.Get("Authorization"), string(b))
			status, respBody := respond(idx, r.Header.Get("Authorization"), string(b))
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(respBody)),
			}, nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
}

// efSSEBuild 把 chunk 对象序列化成 SSE，并补 [DONE]。
func efSSEBuild(chunks ...map[string]any) string {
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

func efChunkFrame(model string, delta map[string]any, finish any) map[string]any {
	choice := map[string]any{"index": 0, "delta": delta}
	if finish != nil {
		choice["finish_reason"] = finish
	}
	return map[string]any{
		"id":      "chatcmpl-ef",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   model,
		"choices": []any{choice},
	}
}

// efTextReply 普通文本回复（带思考签名材料）。
func efTextReply(model, content, reasoning, sig string) string {
	return efSSEBuild(
		efChunkFrame(model, map[string]any{
			"role":              "assistant",
			"content":           content,
			"reasoning_content": reasoning,
			"extra_fields":      map[string]any{"thinking_signature": sig},
		}, nil),
		efChunkFrame(model, map[string]any{}, "stop"),
	)
}

// efSimpleReply 只回一句正文（无 extra_fields）。
func efSimpleReply(model, content string) string {
	return efSSEBuild(
		efChunkFrame(model, map[string]any{"role": "assistant", "content": content}, nil),
		efChunkFrame(model, map[string]any{}, "stop"),
	)
}

// efToolCallReply 带结构化 tool_call 的回复（带思考签名材料）。
func efToolCallReply(model, toolID, sig string) string {
	return efSSEBuild(
		efChunkFrame(model, map[string]any{
			"role":         "assistant",
			"extra_fields": map[string]any{"thinking_signature": sig},
			"tool_calls": []any{map[string]any{
				"index": 0, "id": toolID, "type": "function",
				"function": map[string]any{"name": "lookup", "arguments": "{}"},
			}},
		}, nil),
		efChunkFrame(model, map[string]any{}, "tool_calls"),
	)
}

func efPost(t *testing.T, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

// efOutboundAssistant 解析出站 body 的第一条 assistant 消息。
func efOutboundAssistant(t *testing.T, body string) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(body), &obj); err != nil {
		t.Fatalf("出站 body 不是 JSON: %v body=%s", err, body)
	}
	msgs, _ := obj["messages"].([]any)
	for _, m := range msgs {
		mm, ok := m.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := mm["role"].(string); role == "assistant" {
			return mm
		}
	}
	t.Fatalf("出站 body 无 assistant 消息: %s", body)
	return nil
}

func efExtraSig(m map[string]any) (string, bool) {
	ef, ok := m["extra_fields"].(map[string]any)
	if !ok || len(ef) == 0 {
		return "", false
	}
	sig, _ := ef["thinking_signature"].(string)
	return sig, true
}

// efScopeOf 计算测试账号/模型/会话的缓存 scope。
func efScopeOf(a *auth.Auth, model, convKey string) string {
	return upstream.ExtraScope(a.Realm(), a.UID, a.EnterpriseID, model, convKey)
}

// ---------------------------------------------------------------------------
// 1) 两轮流式采集 + 回填
// ---------------------------------------------------------------------------

func TestExtraFieldsStreamTwoTurnRoundTrip(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		if idx == 0 {
			return 200, efTextReply("glm-5.3", "answer-1", "thought-1", "SIG-1")
		}
		return 200, efSimpleReply("glm-5.3", "answer-2")
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})

	turn1 := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-ef1"},"messages":[{"role":"user","content":"hello"}]}`
	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, efPost(t, turn1))
	if rr1.Code != 200 {
		t.Fatalf("turn1 状态=%d body=%s", rr1.Code, rr1.Body.String())
	}

	turn2 := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-ef1"},"messages":[
		{"role":"user","content":"hello"},
		{"role":"assistant","content":"answer-1","reasoning_content":"thought-1"},
		{"role":"user","content":"again"}
	]}`
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, efPost(t, turn2))
	if rr2.Code != 200 {
		t.Fatalf("turn2 状态=%d body=%s", rr2.Code, rr2.Body.String())
	}

	calls := rec.snapshot()
	if len(calls) != 2 {
		t.Fatalf("上游调用次数=%d want 2", len(calls))
	}
	asst := efOutboundAssistant(t, calls[1].body)
	sig, ok := efExtraSig(asst)
	if !ok || sig != "SIG-1" {
		t.Fatalf("第二轮未回填 extra_fields: %v", asst)
	}
	if asst["reasoning"] != "thought-1" {
		t.Fatalf("reasoning 未归一为 thought-1: %v", asst["reasoning"])
	}
	if _, hasRC := asst["reasoning_content"]; hasRC {
		t.Fatalf("非 DeepSeek 出站不应保留 reasoning_content: %v", asst)
	}
}

// ---------------------------------------------------------------------------
// 2) 两轮非流式采集 + 回填
// ---------------------------------------------------------------------------

func TestExtraFieldsNonStreamTwoTurnRoundTrip(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		if idx == 0 {
			return 200, efTextReply("kimi-k3", "answer-n", "thought-n", "SIG-N")
		}
		return 200, efSimpleReply("kimi-k3", "answer-2")
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})

	turn1 := `{"model":"kimi-k3","metadata":{"conversation_id":"conv-ef2"},"messages":[{"role":"user","content":"hello"}]}`
	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, efPost(t, turn1))
	if rr1.Code != 200 {
		t.Fatalf("turn1 状态=%d body=%s", rr1.Code, rr1.Body.String())
	}

	turn2 := `{"model":"kimi-k3","metadata":{"conversation_id":"conv-ef2"},"messages":[
		{"role":"user","content":"hello"},
		{"role":"assistant","content":"answer-n","reasoning_content":"thought-n"},
		{"role":"user","content":"again"}
	]}`
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, efPost(t, turn2))
	if rr2.Code != 200 {
		t.Fatalf("turn2 状态=%d body=%s", rr2.Code, rr2.Body.String())
	}

	calls := rec.snapshot()
	if len(calls) != 2 {
		t.Fatalf("上游调用次数=%d want 2", len(calls))
	}
	asst := efOutboundAssistant(t, calls[1].body)
	if sig, ok := efExtraSig(asst); !ok || sig != "SIG-N" {
		t.Fatalf("非流式第二轮未回填 extra_fields: %v", asst)
	}
}

// ---------------------------------------------------------------------------
// 3) tool_call_id 锚点回填
// ---------------------------------------------------------------------------

func TestExtraFieldsToolCallAnchorRoundTrip(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		if idx == 0 {
			return 200, efToolCallReply("glm-5.3", "call_1", "SIG-TC")
		}
		return 200, efSimpleReply("glm-5.3", "done")
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})

	turn1 := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-ef3"},"messages":[{"role":"user","content":"use tool"}]}`
	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, efPost(t, turn1))
	if rr1.Code != 200 {
		t.Fatalf("turn1 状态=%d", rr1.Code)
	}

	turn2 := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-ef3"},"messages":[
		{"role":"user","content":"use tool"},
		{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"call_1","content":"result"},
		{"role":"user","content":"continue"}
	]}`
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, efPost(t, turn2))
	if rr2.Code != 200 {
		t.Fatalf("turn2 状态=%d body=%s", rr2.Code, rr2.Body.String())
	}
	calls := rec.snapshot()
	asst := efOutboundAssistant(t, calls[1].body)
	if sig, ok := efExtraSig(asst); !ok || sig != "SIG-TC" {
		t.Fatalf("tool_call_id 锚点未回填: %v", asst)
	}
}

// ---------------------------------------------------------------------------
// 4) 400 + 11159 自愈：同号无签名重试，不罚号
// ---------------------------------------------------------------------------

func TestExtraFieldsBadSignatureSelfHeal(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		if idx == 0 {
			return 200, efTextReply("glm-5.3", "answer-s", "thought-s", "SIG-OLD")
		}
		if strings.Contains(body, "extra_fields") {
			return 400, `{"code":11159,"message":"thinking signature invalid"}`
		}
		return 200, efSimpleReply("glm-5.3", "answer-retry")
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})

	turn1 := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-ef4"},"messages":[{"role":"user","content":"hello"}]}`
	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, efPost(t, turn1))
	if rr1.Code != 200 {
		t.Fatalf("turn1 状态=%d body=%s", rr1.Code, rr1.Body.String())
	}

	turn2 := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-ef4"},"messages":[
		{"role":"user","content":"hello"},
		{"role":"assistant","content":"answer-s","reasoning_content":"thought-s"},
		{"role":"user","content":"again"}
	]}`
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, efPost(t, turn2))
	if rr2.Code != 200 {
		t.Fatalf("自愈后应 200，实际 %d body=%s", rr2.Code, rr2.Body.String())
	}

	calls := rec.snapshot()
	if len(calls) != 3 {
		t.Fatalf("上游调用次数=%d want 3（turn1 + 带签名 + 无签名重试）", len(calls))
	}
	if _, ok := efExtraSig(efOutboundAssistant(t, calls[1].body)); !ok {
		t.Fatal("第一次重试前应已回填签名")
	}
	if _, ok := efExtraSig(efOutboundAssistant(t, calls[2].body)); ok {
		t.Fatalf("剥离签名重试仍携带 extra_fields: %s", calls[2].body)
	}
	if calls[1].auth != calls[2].auth {
		t.Fatalf("自愈重试应同号：%q -> %q", calls[1].auth, calls[2].auth)
	}

	s, ok := p.Status("u1")
	if !ok {
		t.Fatal("账号状态缺失")
	}
	if s.Cooling {
		t.Fatalf("签名失效自愈不应冷却账号: %+v", s)
	}
	if s.ErrTotal != 0 {
		t.Fatalf("签名失效自愈不应记失败: err_total=%d", s.ErrTotal)
	}
	if s.SuccessCount < 2 {
		t.Fatalf("两轮均成功应 success_count>=2, got %d", s.SuccessCount)
	}
}

// ---------------------------------------------------------------------------
// 5) 无签名重试后仍 400：不死循环
// ---------------------------------------------------------------------------

func TestExtraFieldsBadSignatureRetryStillFailsNoLoop(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		if idx == 0 {
			return 200, efTextReply("glm-5.3", "answer-x", "thought-x", "SIG-X")
		}
		// 第二轮起无论是否带 extra 都回签名错误（模拟客户端自带脏签名/上游持续拒绝）。
		return 400, `{"code":11159,"message":"thinking signature invalid"}`
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})

	turn1 := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-ef5"},"messages":[{"role":"user","content":"hello"}]}`
	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, efPost(t, turn1))
	if rr1.Code != 200 {
		t.Fatalf("turn1 状态=%d", rr1.Code)
	}

	turn2 := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-ef5"},"messages":[
		{"role":"user","content":"hello"},
		{"role":"assistant","content":"answer-x","reasoning_content":"thought-x"},
		{"role":"user","content":"again"}
	]}`
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, efPost(t, turn2))
	if rr2.Code == 200 {
		t.Fatalf("持续 400 不应被伪造成成功")
	}

	calls := rec.snapshot()
	// turn1(1) + 带签名(1) + 剥离签名重试(1)，之后不得再重试（无号可换）。
	if len(calls) != 3 {
		t.Fatalf("上游调用次数=%d want 3（自愈只允许一次，且不得死循环）", len(calls))
	}
}

// ---------------------------------------------------------------------------
// 6) 单账号池 / MaxRotate=1 边界：必须拿到一次同号无签名重试
// ---------------------------------------------------------------------------

func TestExtraFieldsBadSignatureSelfHealMaxRotateOne(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		if idx == 0 {
			return 200, efTextReply("glm-5.3", "answer-m", "thought-m", "SIG-M")
		}
		if strings.Contains(body, "extra_fields") {
			return 400, `{"code":11159,"message":"thinking signature invalid"}`
		}
		return 200, efSimpleReply("glm-5.3", "answer-retry")
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	turn1 := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-ef6"},"messages":[{"role":"user","content":"hello"}]}`
	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, efPost(t, turn1))
	if rr1.Code != 200 {
		t.Fatalf("turn1 状态=%d", rr1.Code)
	}

	turn2 := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-ef6"},"messages":[
		{"role":"user","content":"hello"},
		{"role":"assistant","content":"answer-m","reasoning_content":"thought-m"},
		{"role":"user","content":"again"}
	]}`
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, efPost(t, turn2))

	// 契约：同号重试一次不得占用 MaxRotate 名额，单账号池 + MaxRotate=1 也必须成功。
	if rr2.Code != 200 {
		t.Fatalf("MaxRotate=1 时同号无签名重试未发生：状态=%d body=%s（上游调用=%d）",
			rr2.Code, rr2.Body.String(), len(rec.snapshot()))
	}
	calls := rec.snapshot()
	if len(calls) != 3 {
		t.Fatalf("上游调用次数=%d want 3（turn1 + 带签名 + 无签名重试）", len(calls))
	}
}

// ---------------------------------------------------------------------------
// 7) 换号重试（A 429 → B）：B 绝不收到 A 的签名
// ---------------------------------------------------------------------------

func TestExtraFieldsRotationDoesNotLeakSignatureAcrossAccounts(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		switch idx {
		case 0: // turn1：A 成功并产出签名
			return 200, efTextReply("glm-5.3", "answer-a", "thought-a", "SIG-ONLY-A")
		case 1: // turn2 首选 A：429 软限流，触发换号
			return 429, `{"error":{"message":"too many requests"}}`
		default: // B 接收
			return 200, efSimpleReply("glm-5.3", "answer-b")
		}
	})
	p := pool.New("")
	p.SetRandomSource(func(n int64) int64 { return 0 })
	a := &auth.Auth{UID: "A", AccessToken: "at-a", ExpiresAt: 9999999999}
	b := &auth.Auth{UID: "B", AccessToken: "at-b", ExpiresAt: 9999999999}
	p.Add(a)
	p.Add(b)
	p.SetCredits("A", 2000)
	p.SetCredits("B", 1000)
	sess := session.New(session.Config{
		TTL:       time.Minute,
		Store:     newBindStore(),
		Available: p.AvailableUIDs,
	})
	h := NewHandler(Config{Pool: p, Upstream: up, Session: sess})

	turn1 := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-ef7"},"messages":[{"role":"user","content":"hello"}]}`
	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, efPost(t, turn1))
	if rr1.Code != 200 {
		t.Fatalf("turn1 状态=%d", rr1.Code)
	}

	turn2 := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-ef7"},"messages":[
		{"role":"user","content":"hello"},
		{"role":"assistant","content":"answer-a","reasoning_content":"thought-a"},
		{"role":"user","content":"again"}
	]}`
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, efPost(t, turn2))
	if rr2.Code != 200 {
		t.Fatalf("换号后应 200，实际 %d body=%s", rr2.Code, rr2.Body.String())
	}

	calls := rec.snapshot()
	if len(calls) != 3 {
		t.Fatalf("上游调用次数=%d want 3（turn1 + 原号 429 + 换号成功）", len(calls))
	}
	// turn1 实际服务的账号（会话粘性应把 turn2 首跳钉回同一个号）。
	turn1Auth := calls[0].auth
	if turn1Auth == "" {
		t.Fatal("turn1 未记录 Authorization")
	}
	if calls[1].auth != turn1Auth {
		t.Fatalf("turn2 首个尝试应复用会话粘性号 %q，实际 %q", turn1Auth, calls[1].auth)
	}
	if sig, ok := efExtraSig(efOutboundAssistant(t, calls[1].body)); !ok {
		t.Fatalf("原号的尝试应携带原号作用域签名: %s", calls[1].body)
	} else if sig != "SIG-ONLY-A" {
		t.Fatalf("原号签名不符: %q", sig)
	}
	if calls[2].auth == turn1Auth {
		t.Fatalf("429 后应换到另一账号，实际仍是 %q", calls[2].auth)
	}
	if strings.Contains(calls[2].body, "SIG-ONLY-A") || strings.Contains(calls[2].body, "extra_fields") {
		t.Fatalf("换号后的出站 body 泄漏了原号签名: %s", calls[2].body)
	}
}

// ---------------------------------------------------------------------------
// 8) 流内 error 帧：绝不 Commit
// ---------------------------------------------------------------------------

func TestExtraFieldsStreamErrorFrameNotCached(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		// 先发一帧带签名材料的正文，再以 error 帧中止。
		sse := "data: " + mustJSONString(t, efChunkFrame("glm-5.3", map[string]any{
			"role":         "assistant",
			"content":      "partial-answer",
			"extra_fields": map[string]any{"thinking_signature": "SIG-PARTIAL"},
		}, nil)) + "\n\n"
		sse += "data: {\"error\":{\"code\":6004,\"message\":\"rate limited\"}}\n\n"
		sse += "data: [DONE]\n\n"
		return 200, sse
	})
	a := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	p := testPoolWith(a)
	h := NewHandler(Config{Pool: p, Upstream: up})

	body := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-ef8"},"messages":[{"role":"user","content":"hello"}]}`
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, body))

	scope := efScopeOf(a, "glm-5.3", "conv-ef8")
	if _, _, ok := up.ExtraStore().Lookup(scope, nil, "partial-answer", ""); ok {
		t.Fatal("流内 error 帧后仍把残缺签名写入了缓存")
	}
}

// ---------------------------------------------------------------------------
// 9) 非流式聚合失败（截断/解析失败）：绝不 Commit
// ---------------------------------------------------------------------------

func TestExtraFieldsNonStreamParseFailureNotCached(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		// 有正文与签名，但既无 finish_reason 也无 [DONE] → 聚合判截断失败。
		return 200, "data: " + mustJSONString(t, efChunkFrame("glm-5.3", map[string]any{
			"role":         "assistant",
			"content":      "partial-nonstream",
			"extra_fields": map[string]any{"thinking_signature": "SIG-TRUNC"},
		}, nil)) + "\n\n"
	})
	a := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	p := testPoolWith(a)
	h := NewHandler(Config{Pool: p, Upstream: up})

	body := `{"model":"glm-5.3","metadata":{"conversation_id":"conv-ef9"},"messages":[{"role":"user","content":"hello"}]}`
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, body))
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("聚合失败应 502，实际 %d", rr.Code)
	}
	scope := efScopeOf(a, "glm-5.3", "conv-ef9")
	if _, _, ok := up.ExtraStore().Lookup(scope, nil, "partial-nonstream", ""); ok {
		t.Fatal("聚合失败后仍把残缺签名写入了缓存")
	}
}

func mustJSONString(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

// ---------------------------------------------------------------------------
// 10) 客户端中途取消（499）：绝不 Commit
// ---------------------------------------------------------------------------

func TestExtraFieldsClientCancelNotCached(t *testing.T) {
	pr, pw := io.Pipe()
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       pr,
			}, nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
	a := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	p := testPoolWith(a)
	h := NewHandler(Config{Pool: p, Upstream: up})

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(
		`{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-ef10"},"messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		h.ServeHTTP(rr, req)
		close(done)
	}()

	// 先让上游帧进入透传（tap 已吸收 extra_fields），再取消客户端。
	// 刻意不发 finish_reason / [DONE]：流保持未完成，取消必须走 ctx.Done 路径。
	first := "data: " + mustJSONString(t, efChunkFrame("glm-5.3", map[string]any{
		"role":         "assistant",
		"content":      "cancel-partial",
		"extra_fields": map[string]any{"thinking_signature": "SIG-CANCEL"},
	}, nil)) + "\n\n"
	if _, err := io.WriteString(pw, first); err != nil {
		t.Fatalf("write pipe: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("客户端取消后 handler 未退出")
	}
	_ = pw.Close()

	scope := efScopeOf(a, "glm-5.3", "conv-ef10")
	if _, _, ok := up.ExtraStore().Lookup(scope, nil, "cancel-partial", ""); ok {
		t.Fatal("客户端取消（499）后仍把残缺签名写入了缓存")
	}
}

// ---------------------------------------------------------------------------
// 11) 400 自愈主动 EvictScope：下一轮不再注入脏签名、不再白付 400
// ---------------------------------------------------------------------------

func TestExtraFieldsSelfHealEvictsStaleSignatureForNextTurn(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		if idx == 0 {
			return 200, efTextReply("glm-5.3", "answer-ev", "thought-ev", "SIG-DIRTY")
		}
		// 任何携带缓存签名的请求都判签名失效；无签名则正常成功。
		// 重试响应刻意不带新 extra_fields，以验证 EvictScope 是否真的清掉了脏条目。
		if strings.Contains(body, "extra_fields") {
			return 400, `{"code":11159,"message":"thinking signature invalid"}`
		}
		return 200, efSimpleReply("glm-5.3", "answer-clean")
	})
	a := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	p := testPoolWith(a)
	h := NewHandler(Config{Pool: p, Upstream: up})

	turn1 := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-ef11"},"messages":[{"role":"user","content":"hello"}]}`
	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, efPost(t, turn1))
	if rr1.Code != 200 {
		t.Fatalf("turn1 状态=%d body=%s", rr1.Code, rr1.Body.String())
	}

	turn2 := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-ef11"},"messages":[
		{"role":"user","content":"hello"},
		{"role":"assistant","content":"answer-ev","reasoning_content":"thought-ev"},
		{"role":"user","content":"again"}
	]}`
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, efPost(t, turn2))
	if rr2.Code != 200 {
		t.Fatalf("turn2 自愈后应 200，实际 %d body=%s", rr2.Code, rr2.Body.String())
	}
	if got := len(rec.snapshot()); got != 3 {
		t.Fatalf("turn2 上游调用次数=%d want 3（带签名 400 + 无签名重试）", got)
	}

	// 自愈必须主动清除该 scope 的脏签名，而不是只在本轮 skip。
	scope := efScopeOf(a, "glm-5.3", "conv-ef11")
	if _, _, ok := up.ExtraStore().Lookup(scope, nil, "answer-ev", ""); ok {
		t.Fatal("自愈后脏签名仍留在 LRU（下一轮会再次注入）")
	}

	turn3 := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-ef11"},"messages":[
		{"role":"user","content":"hello"},
		{"role":"assistant","content":"answer-ev","reasoning_content":"thought-ev"},
		{"role":"user","content":"again-2"}
	]}`
	rr3 := httptest.NewRecorder()
	h.ServeHTTP(rr3, efPost(t, turn3))
	if rr3.Code != 200 {
		t.Fatalf("turn3 状态=%d body=%s", rr3.Code, rr3.Body.String())
	}

	calls := rec.snapshot()
	// turn1(1) + turn2 两次 + turn3 一次 = 4。若脏签名未被清除，turn3 会先 400
	// 再自愈重试（5 次），本断言即失败。
	if len(calls) != 4 {
		t.Fatalf("上游调用次数=%d want 4（turn3 不应再因脏签名 400）", len(calls))
	}
	if strings.Contains(calls[3].body, "extra_fields") {
		t.Fatalf("turn3 仍注入了已失效签名: %s", calls[3].body)
	}
}

// ---------------------------------------------------------------------------
// 12) 背靠背 assistant 合并时保留客户端 extra_fields（P2-2 管线集成）
// ---------------------------------------------------------------------------

func TestExtraFieldsMergedAdjacentAssistantPreserved(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		return 200, efSimpleReply("kimi-k3", "ok")
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})

	// 两条背靠背 assistant(tool_calls, content="")，各自带客户端 extra_fields；
	// 出站前 mergeAdjacentToolCalls 必须合成一条并保留（一层合并）extra_fields。
	body := `{"model":"kimi-k3","stream":true,"metadata":{"conversation_id":"conv-merge"},"messages":[
		{"role":"user","content":"u"},
		{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}],"extra_fields":{"thinking_signature":"S1","shared":{"a":"1"}}},
		{"role":"assistant","content":"","tool_calls":[{"id":"c2","type":"function","function":{"name":"lookup","arguments":"{}"}}],"extra_fields":{"thinking_signature":"S2","shared":{"b":"2"}}},
		{"role":"tool","tool_call_id":"c1","content":"r1"},
		{"role":"tool","tool_call_id":"c2","content":"r2"},
		{"role":"user","content":"go"}
	]}`
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, body))
	if rr.Code != 200 {
		t.Fatalf("状态=%d body=%s", rr.Code, rr.Body.String())
	}
	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("上游调用次数=%d want 1", len(calls))
	}
	asst := efOutboundAssistant(t, calls[0].body)
	tcs, _ := asst["tool_calls"].([]any)
	if len(tcs) != 2 {
		t.Fatalf("背靠背 assistant 未合并且保留两条调用: tool_calls=%d", len(tcs))
	}
	ef, ok := asst["extra_fields"].(map[string]any)
	if !ok {
		t.Fatalf("合并丢弃了 extra_fields: %v", asst)
	}
	if ef["thinking_signature"] != "S2" {
		t.Fatalf("thinking_signature=%v want S2（后者覆盖）", ef["thinking_signature"])
	}
	sh, _ := ef["shared"].(map[string]any)
	if sh["a"] != "1" || sh["b"] != "2" {
		t.Fatalf("shared 未一层合并: %v", ef["shared"])
	}
}

// ---------------------------------------------------------------------------
// D1 组合回归：DSML 原生工具调用修复 + extra_fields 签名保持（流式 / 非流式）
// ---------------------------------------------------------------------------

const efDSMLPipe = "\uFF5C\uFF5C"

// efDSMLBlock 拼一个与上游原生语法一致的 calls 块（全角竖线分隔）。
func efDSMLBlock(tool string) string {
	p := efDSMLPipe
	return "<" + p + "DSML" + p + " calls>\n" +
		"<" + p + "DSML" + p + ` invoke name="` + tool + `">` + "\n" +
		"<" + p + "DSML" + p + ` parameter name="cmd" string="true">pwd</` + p + "DSML" + p + " parameter>\n" +
		"</" + p + "DSML" + p + " invoke>\n" +
		"</" + p + "DSML" + p + " calls>"
}

// efDSMLReply 上游把工具调用吐成正文标记（带思考签名材料）。
func efDSMLReply(model, tool, sig string) string {
	return efSSEBuild(
		efChunkFrame(model, map[string]any{
			"role":              "assistant",
			"content":           "我来执行：" + efDSMLBlock(tool),
			"reasoning_content": "think",
			"extra_fields":      map[string]any{"thinking_signature": sig},
		}, nil),
		efChunkFrame(model, map[string]any{}, "stop"),
	)
}

// efSSEClientToolCall 从网关写给客户端的 SSE 中提取合成 tool_call id 与正文。
func efSSEClientToolCall(t *testing.T, body string) (id, content string) {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(payload), &obj) != nil {
			continue
		}
		chs, _ := obj["choices"].([]any)
		for _, ci := range chs {
			c, _ := ci.(map[string]any)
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

// efAggClientToolCall 从非流式响应 JSON 中提取合成 tool_call id 与正文。
func efAggClientToolCall(t *testing.T, body string) (id, content string) {
	t.Helper()
	var resp map[string]any
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("非流式响应不是 JSON: %v body=%s", err, body)
	}
	chs, _ := resp["choices"].([]any)
	if len(chs) == 0 {
		t.Fatalf("非流式响应无 choices: %s", body)
	}
	c, _ := chs[0].(map[string]any)
	msg, _ := c["message"].(map[string]any)
	if msg == nil {
		t.Fatalf("非流式响应无 message: %s", body)
	}
	content, _ = msg["content"].(string)
	if tcs, ok := msg["tool_calls"].([]any); ok && len(tcs) > 0 {
		if m, ok := tcs[0].(map[string]any); ok {
			id, _ = m["id"].(string)
		}
	}
	return id, content
}

// efTurn2Replay 构造“客户端按收到报文回放”的第二轮请求体。
func efTurn2Replay(t *testing.T, model, conv, id, content string, stream bool) string {
	t.Helper()
	body := map[string]any{
		"model":    model,
		"stream":   stream,
		"metadata": map[string]any{"conversation_id": conv},
		"tools": []any{map[string]any{
			"type":     "function",
			"function": map[string]any{"name": "exec_command"},
		}},
		"messages": []any{
			map[string]any{"role": "user", "content": "run pwd"},
			map[string]any{
				"role": "assistant", "content": content, "reasoning_content": "think",
				"tool_calls": []any{map[string]any{
					"id": id, "type": "function",
					"function": map[string]any{"name": "exec_command", "arguments": "{}"},
				}},
			},
			map[string]any{"role": "tool", "tool_call_id": id, "content": "/work"},
			map[string]any{"role": "user", "content": "继续"},
		},
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal turn2: %v", err)
	}
	return string(raw)
}

func TestExtraFieldsDSMLRepairStreamRoundTrip(t *testing.T) {
	const model = "deepseek-v4.1-flash"
	const conv = "conv-d1-stream"
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		if idx == 0 {
			return 200, efDSMLReply(model, "exec_command", "SIG-D1S")
		}
		return 200, efSimpleReply(model, "done")
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})

	turn1 := `{"model":"` + model + `","stream":true,"metadata":{"conversation_id":"` + conv + `"},` +
		`"tools":[{"type":"function","function":{"name":"exec_command"}}],` +
		`"messages":[{"role":"user","content":"run pwd"}]}`
	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, efPost(t, turn1))
	if rr1.Code != 200 {
		t.Fatalf("turn1 状态=%d body=%s", rr1.Code, rr1.Body.String())
	}
	body1 := rr1.Body.String()
	if strings.Contains(body1, "extra_fields") || strings.Contains(body1, "SIG-D1S") {
		t.Fatalf("extra_fields 泄漏到客户端 SSE: %s", body1)
	}
	id, content := efSSEClientToolCall(t, body1)
	if id == "" {
		t.Fatalf("修复后客户端未收到合成 tool_call id: %s", body1)
	}
	if content != "我来执行：" {
		t.Fatalf("修复后客户端正文=%q want %q", content, "我来执行：")
	}

	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, efPost(t, efTurn2Replay(t, model, conv, id, content, true)))
	if rr2.Code != 200 {
		t.Fatalf("turn2 状态=%d body=%s", rr2.Code, rr2.Body.String())
	}
	calls := rec.snapshot()
	if len(calls) != 2 {
		t.Fatalf("上游调用次数=%d want 2", len(calls))
	}
	asst := efOutboundAssistant(t, calls[1].body)
	sig, ok := efExtraSig(asst)
	if !ok || sig != "SIG-D1S" {
		t.Fatalf("DSML 修复流第二轮回填签名失败: %v", asst)
	}
}

func TestExtraFieldsDSMLRepairNonStreamRoundTrip(t *testing.T) {
	const model = "deepseek-v4.1-flash"
	const conv = "conv-d1-nonstream"
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		if idx == 0 {
			return 200, efDSMLReply(model, "exec_command", "SIG-D1N")
		}
		return 200, efSimpleReply(model, "done")
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})

	turn1 := `{"model":"` + model + `","metadata":{"conversation_id":"` + conv + `"},` +
		`"tools":[{"type":"function","function":{"name":"exec_command"}}],` +
		`"messages":[{"role":"user","content":"run pwd"}]}`
	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, efPost(t, turn1))
	if rr1.Code != 200 {
		t.Fatalf("turn1 状态=%d body=%s", rr1.Code, rr1.Body.String())
	}
	body1 := rr1.Body.String()
	if strings.Contains(body1, "extra_fields") || strings.Contains(body1, "SIG-D1N") {
		t.Fatalf("extra_fields 泄漏到非流式响应: %s", body1)
	}
	id, content := efAggClientToolCall(t, body1)
	if id == "" {
		t.Fatalf("非流式修复后无合成 tool_call id: %s", body1)
	}
	if content != "我来执行：" {
		t.Fatalf("非流式修复后正文=%q want %q", content, "我来执行：")
	}

	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, efPost(t, efTurn2Replay(t, model, conv, id, content, false)))
	if rr2.Code != 200 {
		t.Fatalf("turn2 状态=%d body=%s", rr2.Code, rr2.Body.String())
	}
	calls := rec.snapshot()
	if len(calls) != 2 {
		t.Fatalf("上游调用次数=%d want 2", len(calls))
	}
	asst := efOutboundAssistant(t, calls[1].body)
	sig, ok := efExtraSig(asst)
	if !ok || sig != "SIG-D1N" {
		t.Fatalf("DSML 修复（非流式）第二轮回填签名失败: %v", asst)
	}
}
