// p1_integration_test.go —— P1-1(gzip) × P1-2(11153 replyAfterTools / kimi call-only)
// × P1-3(路径安全 hideDsh / 动态 11128 降级阶梯) 的跨特性集成审计（QA p1:int:qa-r1）。
//
// 关注点（不是各特性单测的重复，而是它们**串起来**之后的行为）：
//  1. 每一次重试（11128 补逗号 / 11128 systemAsUser / 11153 桥接 / BAD_SIGNATURE 剥离）
//     的出站 body 都必须带 Content-Encoding: gzip 且能解压回**改写后**的 JSON；
//  2. 11128 取证落盘（dumpOutbound）必须仍是**明文** JSON（不能把 gzip 字节写盘）；
//  3. handler 在**未脱敏的原始 body** 上做 CanCommaPause 预判，而真正的补逗号发生在
//     sanitize 之后 —— 当 sanitize 已经把 "powered by …" 组合指纹改写成
//     "operating as a general-purpose assistant" 时，补逗号变成恒等改写（no-op），
//     检查这条预判是否会烧掉一次**逐字节相同**的上游 400（回归见下面的
//     TestP1Dynamic11128SanitizeErasesCommaAnchorWastesRetry）；
//  4. kimi-k3.1-pro 的 call-only 补位 × tool 配对合并 × 11153 桥接 × extra_fields 回填
//     × hideDsh 路径安全：一次 pass 内全部生效且互不破坏；
//  5. 多种 400（11128 → 11153）在同一请求内连续出现时，MaxRotate=1 的自愈阶梯仍能走完，
//     且只有**真正成功**后才学习（失败不得污染降级/桥接缓存）。
package server

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/upstream"
)

// p1Call 记录一次出站调用：原始 wire 字节、Content-Encoding、解压后的明文与解压是否成功。
type p1Call struct {
	auth   string
	ce     string
	raw    []byte
	plain  []byte
	gzipOK bool
}

type p1Recorder struct {
	mu    sync.Mutex
	calls []p1Call
}

func (r *p1Recorder) append(auth, ce string, raw, plain []byte, gzipOK bool) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	idx := len(r.calls)
	r.calls = append(r.calls, p1Call{auth: auth, ce: ce, raw: raw, plain: plain, gzipOK: gzipOK})
	return idx
}

func (r *p1Recorder) snapshot() []p1Call {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]p1Call, len(r.calls))
	copy(out, r.calls)
	return out
}

// newP1Upstream 构造假上游：按 (调用序号, 解压后的明文 body) 决定响应。
// 记录 Content-Encoding 并**真的**解压 gzip，解压失败按 gzipOK=false 记录
// （respond 收到的仍是原始字节，避免测试因解压失败而静默跳过断言）。
func newP1Upstream(rec *p1Recorder, respond func(idx int, plain string) (int, string)) *upstream.Client {
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			ce := r.Header.Get("Content-Encoding")
			plain, ok := raw, true
			if strings.EqualFold(ce, "gzip") {
				plain, ok = p1Gunzip(raw)
			}
			idx := rec.append(r.Header.Get("Authorization"), ce, raw, plain, ok)
			status, respBody := respond(idx, string(plain))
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

func p1Gunzip(b []byte) ([]byte, bool) {
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return b, false
	}
	defer zr.Close()
	out, err := io.ReadAll(zr)
	if err != nil {
		return b, false
	}
	return out, true
}

// p1RequireGzipWire 断言一次出站确实走 gzip 且解压后是合法 JSON。
func p1RequireGzipWire(t *testing.T, i int, c p1Call) {
	t.Helper()
	if !strings.EqualFold(c.ce, "gzip") {
		t.Fatalf("第 %d 次出站 Content-Encoding=%q want gzip（重试链上漏压）", i, c.ce)
	}
	if !c.gzipOK {
		t.Fatalf("第 %d 次出站 gzip 无法解压", i)
	}
	if len(c.raw) >= 2 && c.raw[0] == 0x1f && c.raw[1] == 0x8b && bytes.Equal(c.raw, c.plain) {
		t.Fatalf("第 %d 次出站 body 未被压缩", i)
	}
	var obj map[string]any
	if err := json.Unmarshal(c.plain, &obj); err != nil {
		t.Fatalf("第 %d 次出站解压后不是 JSON: %v body=%s", i, err, c.plain)
	}
	if _, ok := obj["messages"]; !ok {
		t.Fatalf("第 %d 次出站解压后缺 messages: %s", i, c.plain)
	}
}

func p1Messages(t *testing.T, plain []byte) []map[string]any {
	t.Helper()
	var obj struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(plain, &obj); err != nil {
		t.Fatalf("出站 body 不是 JSON: %v body=%s", err, plain)
	}
	return obj.Messages
}

func p1FirstSystem(t *testing.T, plain []byte) string {
	t.Helper()
	msgs := p1Messages(t, plain)
	for _, m := range msgs {
		if r, _ := m["role"].(string); r == "system" {
			s, _ := m["content"].(string)
			return s
		}
	}
	t.Fatalf("出站 body 无 system 消息: %s", plain)
	return ""
}

func p1HasInstructions(plain []byte) bool {
	return strings.Contains(string(plain), "instructions")
}

// ---------------------------------------------------------------------------
// 1) gzip × 动态 11128 阶梯（Stage 1 补逗号）
// ---------------------------------------------------------------------------

func TestP1Gzip11128CommaLadderRetryWireGzip(t *testing.T) {
	rec := &p1Recorder{}
	up := newP1Upstream(rec, func(idx int, plain string) (int, string) {
		if idx == 0 {
			return 400, `{"code":11128,"msg":"request illegal"}`
		}
		return 200, efSimpleReply("glm-5.3", "ok")
	})
	up.SanitizeFingerprints.Store(true)
	up.GzipChatBody.Store(true)
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	h := NewHandler(Config{Pool: testPoolWith(acct), Upstream: up, MaxRotate: 1})

	// 非 DSH 身份句：sanitize 不动它，补逗号在 sanitize 之后仍然有效。
	body := `{"model":"glm-5.3","stream":true,"messages":[
		{"role":"system","content":"You are a coding agent running on Foo"},
		{"role":"user","content":"hello"}]}`
	w := httptest.NewRecorder()
	h.ServeHTTP(w, efPost(t, body))
	if w.Code != 200 {
		t.Fatalf("降级重试后应 200，实际 %d body=%s", w.Code, w.Body.String())
	}
	calls := rec.snapshot()
	if len(calls) != 2 {
		t.Fatalf("上游调用次数=%d want 2（首发 400 + 补逗号重试）", len(calls))
	}
	for i, c := range calls {
		p1RequireGzipWire(t, i, c)
	}
	if got := p1FirstSystem(t, calls[0].plain); got != "You are a coding agent running on Foo" {
		t.Fatalf("首发 system 不应被改写: %q", got)
	}
	const want = "You are a coding agent, running on Foo"
	if got := p1FirstSystem(t, calls[1].plain); got != want {
		t.Fatalf("补逗号重试 system = %q want %q", got, want)
	}
}

// ---------------------------------------------------------------------------
// 2) 【回归】sanitize 先把 "powered by …" 改写掉 ⇒ 补逗号恒为 no-op，不得白烧一次 400
// ---------------------------------------------------------------------------

func TestP1Dynamic11128SanitizeErasesCommaAnchorWastesRetry(t *testing.T) {
	rec := &p1Recorder{}
	up := newP1Upstream(rec, func(idx int, plain string) (int, string) {
		if idx == 0 {
			return 400, `{"code":11128,"msg":"request illegal"}`
		}
		// 只有 systemAsUser（<instructions> 搬运）才放行，模拟"补逗号根本改不动内容"。
		if strings.Contains(plain, "instructions") {
			return 200, efSimpleReply("glm-5.3", "ok")
		}
		return 400, `{"code":11128,"msg":"request illegal"}`
	})
	up.SanitizeFingerprints.Store(true)
	up.GzipChatBody.Store(true)
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	h := NewHandler(Config{Pool: testPoolWith(acct), Upstream: up, MaxRotate: 1})

	// 真实 DSH 身份句：sanitizeBrandRe 把 "powered by DeepSeek Harness" 换成
	// "operating as a general-purpose assistant"，补逗号所需的 "powered by" 锚点随之消失。
	body := `{"model":"glm-5.3","stream":true,"messages":[
		{"role":"system","content":"You are an AI agent powered by DeepSeek Harness."},
		{"role":"user","content":"hello"}]}`
	if !upstream.CanCommaPause([]byte(body)) {
		t.Fatal("前置条件不成立：原始 body 应可补逗号（handler 的 CanCommaPause 才会触发 Stage 1）")
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, efPost(t, body))
	if w.Code != 200 {
		t.Fatalf("两级降级后应 200，实际 %d body=%s", w.Code, w.Body.String())
	}
	calls := rec.snapshot()
	for i, c := range calls {
		p1RequireGzipWire(t, i, c)
	}
	if len(calls) != 2 {
		// 当前实现会在 Stage 1 发一次**与首发逐字节相同**的请求（sanitize 已抹掉锚点），
		// 上游必然再回同一个 400，然后才升级到 Stage 2。
		same := len(calls) >= 2 && bytes.Equal(calls[0].plain, calls[1].plain)
		t.Fatalf("上游调用次数=%d want 2（Stage 1 补逗号在 sanitize 后是 no-op，不应重试）；首发与重试 body 逐字节相同=%v",
			len(calls), same)
	}
	if !p1HasInstructions(calls[1].plain) {
		t.Fatalf("第二次（也是唯一一次有效重试）应为 systemAsUser 形态: %s", calls[1].plain)
	}
}

// ---------------------------------------------------------------------------
// 3) gzip × BAD_SIGNATURE 自愈重试
// ---------------------------------------------------------------------------

func TestP1GzipBadSignatureRetryWireGzip(t *testing.T) {
	rec := &p1Recorder{}
	up := newP1Upstream(rec, func(idx int, plain string) (int, string) {
		if idx == 0 {
			return 200, efTextReply("glm-5.3", "answer-s", "thought-s", "SIG-OLD")
		}
		if strings.Contains(plain, "extra_fields") {
			return 400, `{"code":11159,"message":"thinking signature invalid"}`
		}
		return 200, efSimpleReply("glm-5.3", "answer-retry")
	})
	up.SanitizeFingerprints.Store(true)
	up.GzipChatBody.Store(true)
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	h := NewHandler(Config{Pool: testPoolWith(acct), Upstream: up, MaxRotate: 1})

	turn1 := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-p1-badsig"},"messages":[{"role":"user","content":"hello"}]}`
	w1 := httptest.NewRecorder()
	h.ServeHTTP(w1, efPost(t, turn1))
	if w1.Code != 200 {
		t.Fatalf("turn1 状态=%d body=%s", w1.Code, w1.Body.String())
	}
	turn2 := `{"model":"glm-5.3","stream":true,"metadata":{"conversation_id":"conv-p1-badsig"},"messages":[
		{"role":"user","content":"hello"},
		{"role":"assistant","content":"answer-s","reasoning_content":"thought-s"},
		{"role":"user","content":"again"}]}`
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, efPost(t, turn2))
	if w2.Code != 200 {
		t.Fatalf("自愈后应 200，实际 %d body=%s", w2.Code, w2.Body.String())
	}
	calls := rec.snapshot()
	if len(calls) != 3 {
		t.Fatalf("上游调用次数=%d want 3（turn1 + 带签名 + 剥离签名重试）", len(calls))
	}
	for i, c := range calls {
		p1RequireGzipWire(t, i, c)
	}
	if !strings.Contains(string(calls[1].plain), "extra_fields") {
		t.Fatalf("第一次重试前应已回填签名: %s", calls[1].plain)
	}
	if strings.Contains(string(calls[2].plain), "extra_fields") {
		t.Fatalf("剥离签名重试仍携带 extra_fields: %s", calls[2].plain)
	}
	if calls[1].auth != calls[2].auth {
		t.Fatalf("自愈重试应同号：%q -> %q", calls[1].auth, calls[2].auth)
	}
}

// ---------------------------------------------------------------------------
// 4) gzip × 11153 replyAfterTools 桥接重试
// ---------------------------------------------------------------------------

func TestP1Gzip11153ReplyAfterToolsRetryWireGzip(t *testing.T) {
	rec := &p1Recorder{}
	up := newP1Upstream(rec, func(idx int, plain string) (int, string) {
		if idx == 0 {
			return 400, rat11153Body
		}
		return 200, efSimpleReply("kimi-k3.1-pro", "ok")
	})
	up.SanitizeFingerprints.Store(true)
	up.GzipChatBody.Store(true)
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	h := NewHandler(Config{Pool: testPoolWith(acct), Upstream: up, MaxRotate: 1})

	body := ratBridgeableBody("kimi-k3.1-pro")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, efPost(t, body))
	if w.Code != 200 {
		t.Fatalf("桥接重试后应 200，实际 %d body=%s", w.Code, w.Body.String())
	}
	calls := rec.snapshot()
	if len(calls) != 2 {
		t.Fatalf("上游调用次数=%d want 2（首发 11153 + 桥接重试）", len(calls))
	}
	for i, c := range calls {
		p1RequireGzipWire(t, i, c)
	}
	if ratBridged(string(calls[0].plain)) {
		t.Fatalf("首发不应已桥接: %s", calls[0].plain)
	}
	if !ratBridged(string(calls[1].plain)) {
		t.Fatalf("重试出站未插入桥接 assistant: %s", calls[1].plain)
	}
}

// ---------------------------------------------------------------------------
// 5) gzip × dumpOutbound：取证落盘必须是明文，不能写 gzip 字节
// ---------------------------------------------------------------------------

func TestP1GzipDumpOutboundPlaintext(t *testing.T) {
	dir := t.TempDir()
	rec := &p1Recorder{}
	up := newP1Upstream(rec, func(idx int, plain string) (int, string) {
		if idx == 0 {
			return 400, `{"code":11128,"msg":"request illegal"}`
		}
		return 200, efSimpleReply("glm-5.3", "ok")
	})
	up.SanitizeFingerprints.Store(true)
	up.GzipChatBody.Store(true)
	up.SetOutboundDumpDir(dir)
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	h := NewHandler(Config{Pool: testPoolWith(acct), Upstream: up, MaxRotate: 1})

	body := `{"model":"glm-5.3","stream":true,"messages":[
		{"role":"system","content":"You are a coding agent running on Foo"},
		{"role":"user","content":"hello"}]}`
	w := httptest.NewRecorder()
	h.ServeHTTP(w, efPost(t, body))
	if w.Code != 200 {
		t.Fatalf("降级重试后应 200，实际 %d", w.Code)
	}
	calls := rec.snapshot()
	if len(calls) != 2 {
		t.Fatalf("上游调用次数=%d want 2", len(calls))
	}
	p1RequireGzipWire(t, 0, calls[0])

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取证目录失败: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("取证落盘文件数=%d want 1（仅 11128 那次）", len(entries))
	}
	dumped, err := os.ReadFile(dir + string(os.PathSeparator) + entries[0].Name())
	if err != nil {
		t.Fatalf("读取取证文件失败: %v", err)
	}
	if len(dumped) >= 2 && dumped[0] == 0x1f && dumped[1] == 0x8b {
		t.Fatalf("取证文件是 gzip 字节（应为明文 JSON）")
	}
	var obj map[string]any
	if err := json.Unmarshal(dumped, &obj); err != nil {
		t.Fatalf("取证文件不是 JSON: %v body=%s", err, dumped)
	}
	if !bytes.Equal(dumped, calls[0].plain) {
		t.Fatalf("取证内容应与本次出站明文一致（打码不该改动本 body）\ndump=%s\nwire=%s", dumped, calls[0].plain)
	}
}

// ---------------------------------------------------------------------------
// 6) kimi-k3.1-pro + tool 配对 + 11153 桥接 + extra_fields + hideDsh 路径安全
// ---------------------------------------------------------------------------

func TestP1CombinedKimiPairingBridgeExtraHideDSH(t *testing.T) {
	rec := &p1Recorder{}
	up := newP1Upstream(rec, func(idx int, plain string) (int, string) {
		if idx == 0 {
			return 200, efTextReply("kimi-k3.1-pro", "answer-1", "thought-1", "SIG-1")
		}
		if idx == 1 {
			return 400, rat11153Body
		}
		return 200, efSimpleReply("kimi-k3.1-pro", "ok")
	})
	up.SanitizeFingerprints.Store(true)
	up.GzipChatBody.Store(true)
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	h := NewHandler(Config{Pool: testPoolWith(acct), Upstream: up, MaxRotate: 1})

	turn1 := `{"model":"kimi-k3.1-pro","stream":true,"metadata":{"conversation_id":"conv-p1-combined"},"messages":[{"role":"user","content":"hello"}]}`
	w1 := httptest.NewRecorder()
	h.ServeHTTP(w1, efPost(t, turn1))
	if w1.Code != 200 {
		t.Fatalf("turn1 状态=%d body=%s", w1.Code, w1.Body.String())
	}

	sys := "You are an AI agent powered by DeepSeek Harness. Paths: /root/DSH/config.json and env DSH_HOME. DeepSeek Harness (Web GUI) is running."
	rawSys, _ := json.Marshal(sys)
	turn2 := `{"model":"kimi-k3.1-pro","stream":true,"metadata":{"conversation_id":"conv-p1-combined"},
		"tools":[{"type":"function","function":{"name":"lookup","description":"Use DSH to inspect files; see DSH.md","parameters":{"type":"object","properties":{}}}}],
		"messages":[
		{"role":"system","content":` + string(rawSys) + `},
		{"role":"user","content":"hello"},
		{"role":"assistant","content":"answer-1","reasoning_content":"thought-1"},
		{"role":"user","content":"use tool"},
		{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"assistant","content":"","tool_calls":[{"id":"c2","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"r1"},
		{"role":"tool","tool_call_id":"c2","content":"r2"},
		{"role":"user","content":"continue"}]}`
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, efPost(t, turn2))
	if w2.Code != 200 {
		t.Fatalf("turn2 状态=%d body=%s", w2.Code, w2.Body.String())
	}
	calls := rec.snapshot()
	if len(calls) != 3 {
		t.Fatalf("上游调用次数=%d want 3（turn1 + 11153 首发 + 桥接重试）", len(calls))
	}
	final := calls[2]
	p1RequireGzipWire(t, 2, final)
	if !ratBridged(string(final.plain)) {
		t.Fatalf("最终出站未桥接: %s", final.plain)
	}

	// hideDsh：路径保留、散文品牌隐藏（system + tools 描述）。
	gotSys := p1FirstSystem(t, final.plain)
	if !strings.Contains(gotSys, "/root/DSH/config.json") {
		t.Fatalf("system 里的 /root/DSH 路径被破坏: %q", gotSys)
	}
	if !strings.Contains(gotSys, "DSH_HOME") {
		t.Fatalf("system 里的 DSH_HOME 环境变量被破坏: %q", gotSys)
	}
	if strings.Contains(gotSys, "DeepSeek Harness") {
		t.Fatalf("system 仍含 DeepSeek Harness 品牌: %q", gotSys)
	}
	if n := strings.Count(gotSys, "DSH"); n != 2 {
		t.Fatalf("system 里裸 DSH 未被隐藏或路径被误改（DSH 出现 %d 次，want 2 处路径）: %q", n, gotSys)
	}

	var outObj struct {
		Tools []struct {
			Function struct {
				Description string `json:"description"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(final.plain, &outObj); err != nil {
		t.Fatalf("最终出站 body 解析失败: %v", err)
	}
	desc := outObj.Tools[0].Function.Description
	if strings.Contains(desc, "Use DSH to") {
		t.Fatalf("tools 描述里的散文 DSH 未隐藏: %q", desc)
	}
	if !strings.Contains(desc, "DSH.md") {
		t.Fatalf("tools 描述里的 DSH.md 路径被破坏: %q", desc)
	}

	// tool 配对合并 + call-only 补空格 + extra_fields 回填。
	msgs := p1Messages(t, final.plain)
	withCalls := 0
	var callMsg map[string]any
	for _, m := range msgs {
		if r, _ := m["role"].(string); r != "assistant" {
			continue
		}
		if tcs, _ := m["tool_calls"].([]any); len(tcs) > 0 {
			withCalls++
			callMsg = m
		}
	}
	if withCalls != 1 {
		t.Fatalf("背靠背 tool_calls 未合并：带 tool_calls 的 assistant 条数=%d want 1\n%s", withCalls, final.plain)
	}
	if tcs, _ := callMsg["tool_calls"].([]any); len(tcs) != 2 {
		t.Fatalf("合并后 tool_calls 数=%d want 2", len(tcs))
	}
	if c, ok := callMsg["content"].(string); !ok || c != " " {
		t.Fatalf("call-only 模型空 content 未补单个空格: %#v", callMsg["content"])
	}

	injected := false
	for _, m := range msgs {
		if c, _ := m["content"].(string); c != "answer-1" {
			continue
		}
		if sig, ok := efExtraSig(m); ok && sig == "SIG-1" {
			injected = true
		}
	}
	if !injected {
		t.Fatalf("extra_fields 未回填到 answer-1 assistant（或与 hideDsh/桥接互相破坏）: %s", final.plain)
	}
}

// ---------------------------------------------------------------------------
// 7) MaxRotate=1 下多种 400 连续出现（11128 → 11153），阶梯走完且成功后学习
// ---------------------------------------------------------------------------

func TestP1MultiError400LadderMaxRotateOne(t *testing.T) {
	rec := &p1Recorder{}
	up := newP1Upstream(rec, func(idx int, plain string) (int, string) {
		switch idx {
		case 0:
			return 400, `{"code":11128,"msg":"request illegal"}`
		case 1:
			return 400, rat11153Body
		}
		return 200, efSimpleReply("glm-5.3", "ok")
	})
	up.SanitizeFingerprints.Store(true)
	up.GzipChatBody.Store(true)
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	h := NewHandler(Config{Pool: testPoolWith(acct), Upstream: up, MaxRotate: 1})

	body := `{"model":"glm-5.3","stream":true,"messages":[
		{"role":"system","content":"You are a coding agent running on Foo"},
		{"role":"user","content":"use tool"},
		{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"r1"},
		{"role":"user","content":"continue"}]}`
	w := httptest.NewRecorder()
	h.ServeHTTP(w, efPost(t, body))
	if w.Code != 200 {
		t.Fatalf("阶梯走完后应 200，实际 %d body=%s", w.Code, w.Body.String())
	}
	calls := rec.snapshot()
	if len(calls) != 3 {
		t.Fatalf("上游调用次数=%d want 3（11128 + 11153 + 成功）", len(calls))
	}
	for i, c := range calls {
		p1RequireGzipWire(t, i, c)
	}
	const wantComma = "You are a coding agent, running on Foo"
	if got := p1FirstSystem(t, calls[1].plain); got != wantComma {
		t.Fatalf("第二跳 system = %q want %q", got, wantComma)
	}
	if got := p1FirstSystem(t, calls[2].plain); got != wantComma {
		t.Fatalf("第三跳应保留补逗号 system = %q want %q", got, wantComma)
	}
	if !ratBridged(string(calls[2].plain)) {
		t.Fatalf("第三跳应同时桥接: %s", calls[2].plain)
	}

	hash := fbPreparedSystemHash(t, body)
	if got := up.SystemFallbackStore().Mode(acct.Realm(), hash); got != upstream.FallbackCommaPaused {
		t.Fatalf("成功后应学习 comma 档，Mode=%v", got)
	}
	if !up.AfterToolsStore().Has(acct.Realm(), "glm-5.3") {
		t.Fatalf("成功后应学习 replyAfterTools（realm=%s model=glm-5.3）", acct.Realm())
	}
}

// ---------------------------------------------------------------------------
// 8) 阶梯全程失败：不得污染降级/桥接缓存
// ---------------------------------------------------------------------------

func TestP1FailedLadderDoesNotPoisonCaches(t *testing.T) {
	rec := &p1Recorder{}
	up := newP1Upstream(rec, func(idx int, plain string) (int, string) {
		return 400, `{"code":11128,"msg":"request illegal"}`
	})
	up.SanitizeFingerprints.Store(true)
	up.GzipChatBody.Store(true)
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	h := NewHandler(Config{Pool: testPoolWith(acct), Upstream: up, MaxRotate: 1})

	body := `{"model":"glm-5.3","stream":true,"messages":[
		{"role":"system","content":"You are a coding agent running on Foo"},
		{"role":"user","content":"use tool"},
		{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"r1"},
		{"role":"user","content":"continue"}]}`
	w := httptest.NewRecorder()
	h.ServeHTTP(w, efPost(t, body))
	if w.Code == 200 {
		t.Fatalf("上游全程 11128 不可能 200")
	}
	calls := rec.snapshot()
	if len(calls) != 3 {
		t.Fatalf("上游调用次数=%d want 3（首发 + comma + systemAsUser，之后不再重试）", len(calls))
	}
	for i, c := range calls {
		p1RequireGzipWire(t, i, c)
	}
	if !p1HasInstructions(calls[2].plain) {
		t.Fatalf("第三跳应为 systemAsUser 形态: %s", calls[2].plain)
	}

	hash := fbPreparedSystemHash(t, body)
	if got := up.SystemFallbackStore().Mode(acct.Realm(), hash); got != upstream.FallbackNone {
		t.Fatalf("失败重试污染了降级缓存：Mode=%v", got)
	}
	if up.AfterToolsStore().Has(acct.Realm(), "glm-5.3") {
		t.Fatal("失败重试污染了 replyAfterTools 学习集")
	}
}

// ---------------------------------------------------------------------------
// 9) 【对称回归】尾部孤儿 tool 被 cleanupOrphanToolCalls 删除后，不得白烧一次 11153 重试
//
// 原始入站体尾部是 tool -> user（旧实现 CanReplyAfterTools(raw) 为 true），但 tool 配对
// 清理会删掉孤儿 tool，出站尾巴已不可桥接。修复后 handler 改用钩子内的
// CanReplyAfterToolsOut（工具对归并 + system 降级之后、桥接之前）判定，应**只发一次**
// 请求而不是花一次注定 no-op 的重试。
// ---------------------------------------------------------------------------

func TestP1OrphanTrailingToolNoWastedRetry(t *testing.T) {
	rec := &p1Recorder{}
	up := newP1Upstream(rec, func(idx int, plain string) (int, string) {
		if idx > 0 {
			return 200, efSimpleReply("kimi-k3.1-pro", "unexpected")
		}
		return 400, rat11153Body
	})
	up.SanitizeFingerprints.Store(true)
	up.GzipChatBody.Store(true)
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	h := NewHandler(Config{Pool: testPoolWith(acct), Upstream: up, MaxRotate: 1})

	// c1 声明的 tool_calls 无配对结果（被 cleanup 删除）；尾部 tool c9 是孤儿（整条删除）。
	body := `{"model":"kimi-k3.1-pro","stream":true,"messages":[
		{"role":"user","content":"u"},
		{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c9","content":"orphan"},
		{"role":"user","content":"go"}]}`
	if !upstream.CanReplyAfterTools([]byte(body)) {
		t.Fatal("前置条件不成立：原始 body 尾部应可判定为可桥接（旧判定）")
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, efPost(t, body))
	if w.Code == 200 {
		t.Fatalf("孤儿 tool 被清理后桥接不可能生效，不应伪造成功")
	}
	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("上游调用次数=%d want 1（出站尾巴已不可桥接，不应发起注定 no-op 的 11153 重试）", len(calls))
	}
	p1RequireGzipWire(t, 0, calls[0])
	if ratBridged(string(calls[0].plain)) {
		t.Fatalf("出站不应插入桥接 assistant: %s", calls[0].plain)
	}
	if idx := ratToolIndex(p1Messages(t, calls[0].plain)); idx >= 0 {
		t.Fatalf("出站仍含 tool 消息（孤儿未清理）: %s", calls[0].plain)
	}
}
