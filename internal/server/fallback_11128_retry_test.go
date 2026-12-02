package server

// P1-3 独立 QA：动态 11128 降级阶梯的端到端行为。
//
// 复用 extra_fields_retry_test.go 的 fake upstream / SSE 工具（同包测试助手）：
//   - MaxRotate=1 下第一跳 400(11128) -> 第二跳补逗号成功；
//   - ErrContentBlocked 的 400 不得触发降级重试；
//   - SanitizeFingerprints=false 时既不重试也不学习；
//   - 逗号仍被拒 -> 升级 systemAsUser 并成功 -> 缓存提升为 SystemAsUser；
//   - 降级重试自身失败 -> 不写缓存，正常走 503 终态；
//   - 逗号只改到 assistant（system 未动）-> 不写 comma 缓存。

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/upstream"
)

const fbIllegalBody = `{"code":11128,"msg":"request illegal"}`

func fbOutboundMessages(t *testing.T, body string) []any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(body), &obj); err != nil {
		t.Fatalf("出站 body 不是 JSON: %v body=%s", err, body)
	}
	msgs, _ := obj["messages"].([]any)
	return msgs
}

// fbPreparedSystemHash 复现 handler 出站前的 system 指纹口径：
// 先按 sanitize=true 做同一套 payload 改写，再对改写后的消息树取 SystemKeyHash。
func fbPreparedSystemHash(t *testing.T, body string) string {
	t.Helper()
	prepared := upstream.PrepareBodyOpt([]byte(body), true)
	var obj map[string]any
	if err := json.Unmarshal(prepared, &obj); err != nil {
		t.Fatalf("prepared body 不是 JSON: %v body=%s", err, prepared)
	}
	h := upstream.SystemKeyHash(obj)
	if h == "" {
		t.Fatalf("测试请求应产生非空 system 指纹: %s", prepared)
	}
	return h
}

func fbChatBody(system, user string) string {
	return `{"model":"glm-5.3","stream":true,"messages":[{"role":"system","content":` +
		fbJSONString(system) + `},{"role":"user","content":` + fbJSONString(user) + `}]}`
}

func fbJSONString(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

func TestFallback11128CommaRetryMaxRotateOne(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		if idx == 0 {
			return 400, fbIllegalBody
		}
		return 200, efSimpleReply("glm-5.3", "ok")
	})
	up.SanitizeFingerprints.Store(true)
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	p := testPoolWith(acct)
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	body := fbChatBody("You are a coding agent running on Foo", "hello")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, body))
	if rr.Code != 200 {
		t.Fatalf("降级重试后应 200，实际 %d body=%s", rr.Code, rr.Body.String())
	}
	calls := rec.snapshot()
	if len(calls) != 2 {
		t.Fatalf("上游调用次数=%d want 2（原始 + 补逗号重试）", len(calls))
	}

	first := fbOutboundMessages(t, calls[0].body)
	if got := first[0].(map[string]any)["content"]; got != "You are a coding agent running on Foo" {
		t.Fatalf("第一跳 system 不应被改写: %q", got)
	}
	second := fbOutboundMessages(t, calls[1].body)
	const want = "You are a coding agent, running on Foo"
	if got := second[0].(map[string]any)["content"]; got != want {
		t.Fatalf("第二跳 system = %q, want %q（补逗号未生效）", got, want)
	}

	hash := fbPreparedSystemHash(t, body)
	if got := up.SystemFallbackStore().Mode(acct.Realm(), hash); got != upstream.FallbackCommaPaused {
		t.Fatalf("成功学习后 Mode = %v, want FallbackCommaPaused", got)
	}

	// 同指纹的后续请求应直接命中缓存档，只需一次上游调用。
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, efPost(t, body))
	if rr2.Code != 200 {
		t.Fatalf("缓存命中后应 200，实际 %d body=%s", rr2.Code, rr2.Body.String())
	}
	calls = rec.snapshot()
	if len(calls) != 3 {
		t.Fatalf("缓存命中后上游调用总数=%d want 3（不应再吃一次 400）", len(calls))
	}
	if got := fbOutboundMessages(t, calls[2].body)[0].(map[string]any)["content"]; got != want {
		t.Fatalf("缓存档出站 system = %q, want %q", got, want)
	}
}

func TestFallback11128ContentBlockedNotRetried(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		return 400, `{"code":11128,"msg":"blocked by security policy"}`
	})
	up.SanitizeFingerprints.Store(true)
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, fbChatBody("You are a coding agent running on Foo", "hello")))
	if rr.Code != 400 {
		t.Fatalf("内容拦截应回 400，实际 %d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "content_blocked") {
		t.Fatalf("内容拦截应回 content_blocked，实际 body=%s", rr.Body.String())
	}
	if calls := rec.snapshot(); len(calls) != 1 {
		t.Fatalf("ErrContentBlocked 不得触发降级重试：上游调用=%d want 1", len(calls))
	}
}

func TestFallback11128SanitizeDisabledNoRetryNoLearning(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		return 400, fbIllegalBody
	})
	up.SanitizeFingerprints.Store(false) // 零值即 false，这里显式表达契约
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	p := testPoolWith(acct)
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	body := fbChatBody("You are a coding agent running on Foo", "hello")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, body))
	if rr.Code == 200 {
		t.Fatalf("脱敏关闭时不应降级成功，body=%s", rr.Body.String())
	}
	if calls := rec.snapshot(); len(calls) != 1 {
		t.Fatalf("脱敏关闭时不得重试：上游调用=%d want 1", len(calls))
	}
	hash := fbPreparedSystemHash(t, body)
	if got := up.SystemFallbackStore().Mode(acct.Realm(), hash); got != upstream.FallbackNone {
		t.Fatalf("脱敏关闭时不得学习：Mode=%v", got)
	}
}

func TestFallback11128LadderEscalatesToSystemAsUser(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		if idx < 2 {
			return 400, fbIllegalBody
		}
		return 200, efSimpleReply("glm-5.3", "ok")
	})
	up.SanitizeFingerprints.Store(true)
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	p := testPoolWith(acct)
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	body := fbChatBody("You are a coding agent running on Foo", "hello")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, body))
	if rr.Code != 200 {
		t.Fatalf("systemAsUser 升级后应 200，实际 %d body=%s", rr.Code, rr.Body.String())
	}
	calls := rec.snapshot()
	if len(calls) != 3 {
		t.Fatalf("上游调用次数=%d want 3（原始 + 逗号 + systemAsUser）", len(calls))
	}

	// 第一跳原样、第二跳补逗号、第三跳 system 搬进 user。
	if got := fbOutboundMessages(t, calls[0].body)[0].(map[string]any)["content"]; got != "You are a coding agent running on Foo" {
		t.Fatalf("第一跳 system = %q", got)
	}
	if got := fbOutboundMessages(t, calls[1].body)[0].(map[string]any)["content"]; got != "You are a coding agent, running on Foo" {
		t.Fatalf("第二跳（逗号）system = %q", got)
	}
	third := fbOutboundMessages(t, calls[2].body)
	if len(third) != 2 {
		t.Fatalf("systemAsUser 后消息数=%d want 2: %v", len(third), third)
	}
	head := third[0].(map[string]any)
	if head["role"] != "system" || head["content"] != "You are a helpful assistant." {
		t.Fatalf("systemAsUser 队首不是默认 system: %v", head)
	}
	u := third[1].(map[string]any)
	if u["role"] != "user" {
		t.Fatalf("systemAsUser 第二条不是 user: %v", u)
	}
	wantContent := "<instructions>\nYou are a coding agent running on Foo\n</instructions>\n\nhello"
	if u["content"] != wantContent {
		t.Fatalf("systemAsUser user content = %q, want %q", u["content"], wantContent)
	}

	hash := fbPreparedSystemHash(t, body)
	if got := up.SystemFallbackStore().Mode(acct.Realm(), hash); got != upstream.FallbackSystemAsUser {
		t.Fatalf("升级成功后 Mode = %v, want FallbackSystemAsUser（缓存提升）", got)
	}

	// 提升后同指纹的后续请求直接走 systemAsUser（不得回退到 comma），且只需一次上游调用。
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, efPost(t, body))
	if rr2.Code != 200 {
		t.Fatalf("缓存提升后应 200，实际 %d body=%s", rr2.Code, rr2.Body.String())
	}
	calls = rec.snapshot()
	if len(calls) != 4 {
		t.Fatalf("缓存提升后上游调用总数=%d want 4（后续请求应一次成功）", len(calls))
	}
	after := fbOutboundMessages(t, calls[3].body)
	if head := after[0].(map[string]any); head["role"] != "system" || head["content"] != "You are a helpful assistant." {
		t.Fatalf("提升后仍走了 comma（队首不是默认 system）: %v", after)
	} else if !strings.HasPrefix(after[1].(map[string]any)["content"].(string), "<instructions>\n") {
		t.Fatalf("提升后第二条不是 instructions user: %v", after)
	}
}

func TestFallback11128NoLearningWhenFallbackFails(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		return 400, fbIllegalBody
	})
	up.SanitizeFingerprints.Store(true)
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	p := testPoolWith(acct)
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	body := fbChatBody("You are a coding agent running on Foo", "hello")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, body))
	// 三级全败：原始 + 逗号 + systemAsUser，之后正常进入 503 终态（不得伪成功）。
	if rr.Code != 503 {
		t.Fatalf("全部降级仍失败时应走正常 503 终态，实际 %d body=%s", rr.Code, rr.Body.String())
	}
	if calls := rec.snapshot(); len(calls) != 3 {
		t.Fatalf("上游调用次数=%d want 3（两次降级各一次）", len(calls))
	}
	hash := fbPreparedSystemHash(t, body)
	if got := up.SystemFallbackStore().Mode(acct.Realm(), hash); got != upstream.FallbackNone {
		t.Fatalf("降级重试失败不得学习：Mode=%v", got)
	}
}

func TestFallback11128NoCommaLearningWhenSystemUntouched(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		if idx == 0 {
			return 400, fbIllegalBody
		}
		return 200, efSimpleReply("glm-5.3", "ok")
	})
	up.SanitizeFingerprints.Store(true)
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	p := testPoolWith(acct)
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	// 身份句只出现在 assistant 历史里：补逗号会改到它，但 system 未被触碰。
	body := `{"model":"glm-5.3","stream":true,"messages":[` +
		`{"role":"system","content":"plain system"},` +
		`{"role":"assistant","content":"You are a coding agent running on Foo"},` +
		`{"role":"user","content":"hello"}]}`
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, body))
	if rr.Code != 200 {
		t.Fatalf("comma 重试后应 200，实际 %d body=%s", rr.Code, rr.Body.String())
	}
	if calls := rec.snapshot(); len(calls) != 2 {
		t.Fatalf("上游调用次数=%d want 2（原始 + 逗号重试）", len(calls))
	}
	hash := fbPreparedSystemHash(t, body)
	if got := up.SystemFallbackStore().Mode(acct.Realm(), hash); got != upstream.FallbackNone {
		t.Fatalf("system 未被逗号触碰时不得学习：Mode=%v", got)
	}
}

// TestFallback11128DirectSystemAsUserWhenCommaImpossible 覆盖"补逗号不可行"的阶梯：
// system 文本不含身份句（CanCommaPause=false）时，第一跳 400 直接升级 systemAsUser，
// 不浪费一次必然无效的 comma 往返。
func TestFallback11128DirectSystemAsUserWhenCommaImpossible(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		if idx == 0 {
			return 400, fbIllegalBody
		}
		return 200, efSimpleReply("glm-5.3", "ok")
	})
	up.SanitizeFingerprints.Store(true)
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	p := testPoolWith(acct)
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	body := fbChatBody("plain system instruction", "hello")
	if upstream.CanCommaPause([]byte(body)) {
		t.Fatal("前提不成立：该 body 不应可补逗号")
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, body))
	if rr.Code != 200 {
		t.Fatalf("systemAsUser 后应 200，实际 %d body=%s", rr.Code, rr.Body.String())
	}
	calls := rec.snapshot()
	if len(calls) != 2 {
		t.Fatalf("上游调用次数=%d want 2（原始 + systemAsUser，无 comma 往返）", len(calls))
	}
	second := fbOutboundMessages(t, calls[1].body)
	if head := second[0].(map[string]any); head["role"] != "system" || head["content"] != "You are a helpful assistant." {
		t.Fatalf("第二跳队首不是默认 system: %v", second)
	}
	wantUser := "<instructions>\nplain system instruction\n</instructions>\n\nhello"
	if got := second[1].(map[string]any)["content"]; got != wantUser {
		t.Fatalf("systemAsUser user content = %q, want %q", got, wantUser)
	}
	hash := fbPreparedSystemHash(t, body)
	if got := up.SystemFallbackStore().Mode(acct.Realm(), hash); got != upstream.FallbackSystemAsUser {
		t.Fatalf("升级成功后 Mode = %v, want FallbackSystemAsUser", got)
	}
}

// TestFallback11128CachedCommaShortCircuits 覆盖学习后的快路径：同指纹请求首跳即补逗号，
// 不先吃一次 400。
func TestFallback11128CachedCommaShortCircuits(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		return 200, efSimpleReply("glm-5.3", "ok")
	})
	up.SanitizeFingerprints.Store(true)
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	p := testPoolWith(acct)
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	body := fbChatBody("You are a coding agent running on Foo", "hello")
	hash := fbPreparedSystemHash(t, body)
	up.SystemFallbackStore().MarkComma(acct.Realm(), hash)

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, body))
	if rr.Code != 200 {
		t.Fatalf("缓存命中后应 200，实际 %d body=%s", rr.Code, rr.Body.String())
	}
	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("缓存命中应只调用一次上游，实际 %d", len(calls))
	}
	const want = "You are a coding agent, running on Foo"
	if got := fbOutboundMessages(t, calls[0].body)[0].(map[string]any)["content"]; got != want {
		t.Fatalf("缓存档出站 system = %q, want %q", got, want)
	}
}

// TestFallback11128CachedSystemAsUserStaysRefused 覆盖"已到最高档仍被拒"：
// 缓存为 systemAsUser 时首跳就应用它；再吃 400 不得回退 comma 或重复 systemAsUser。
func TestFallback11128CachedSystemAsUserStaysRefused(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		return 400, fbIllegalBody
	})
	up.SanitizeFingerprints.Store(true)
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	p := testPoolWith(acct)
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	body := fbChatBody("You are a coding agent running on Foo", "hello")
	hash := fbPreparedSystemHash(t, body)
	up.SystemFallbackStore().MarkSystemAsUser(acct.Realm(), hash)

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, body))
	if rr.Code == 200 {
		t.Fatalf("上游持续 400 时不应伪成功: %s", rr.Body.String())
	}
	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("已到最高档时不得再重试：上游调用=%d want 1", len(calls))
	}
	first := fbOutboundMessages(t, calls[0].body)
	if head := first[0].(map[string]any); head["role"] != "system" || head["content"] != "You are a helpful assistant." {
		t.Fatalf("首跳未应用缓存 systemAsUser: %v", first)
	}
	if got := up.SystemFallbackStore().Mode(acct.Realm(), hash); got != upstream.FallbackSystemAsUser {
		t.Fatalf("失败不得降级/回退缓存：Mode=%v", got)
	}
}

// TestFallback11128Non400ChannelRefusedNotRetried 钉住谓词边界：只有 400 才降级；
// 403 即使带 11128 request illegal 也不得触发改写重试。
func TestFallback11128Non400ChannelRefusedNotRetried(t *testing.T) {
	rec := efRecorder{}
	up := newEFUpstream(&rec, func(idx int, authz, body string) (int, string) {
		return 403, fbIllegalBody
	})
	up.SanitizeFingerprints.Store(true)
	acct := &auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}
	p := testPoolWith(acct)
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})

	body := fbChatBody("You are a coding agent running on Foo", "hello")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, efPost(t, body))
	if rr.Code == 200 {
		t.Fatalf("403 不应伪成功: %s", rr.Body.String())
	}
	if calls := rec.snapshot(); len(calls) != 1 {
		t.Fatalf("非 400 不得触发降级重试：上游调用=%d want 1", len(calls))
	}
	hash := fbPreparedSystemHash(t, body)
	if got := up.SystemFallbackStore().Mode(acct.Realm(), hash); got != upstream.FallbackNone {
		t.Fatalf("非 400 不得学习：Mode=%v", got)
	}
}
