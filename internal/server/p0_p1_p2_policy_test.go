// p0_p1_p2_policy_test.go QA 回归（server 侧）：
//   - P0-1 请求前预刷新走 RefreshTokenIfNeeded（单飞内原子落盘新 token）；
//   - P0-2 ErrAuthInvalid：刷新失败命中 revoked（含 chat 401 的 WWW-Authenticate challenge）立即禁用；
//   - P1-2 纯孤立 DSML 闭合标签：流式写 error 帧 / 非流式 502，且绝不冷却/熔断账号；
//   - P1-3 14024 无重置时间也只按 (uid, model) 冷却，不写账号级 until；
//   - P2-3 免鉴权 CORS 仅放行/回显回环 Origin（+ Vary: Origin），有密钥时保持 `*`。
package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/upstream"
)

func policyOrphanClose(kw string) string {
	return "</" + "\uFF5C\uFF5C" + "DSML" + "\uFF5C\uFF5C" + " " + kw + ">"
}

// TestPolicy14024WithoutResetCoolsOnlyModel 14024（UsageLimitExceededModelPool）
// 即使不带重置时间，也只冷却该 (账号, 模型)，绝不能退化成整号冷却。
func TestPolicy14024WithoutResetCoolsOnlyModel(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return http.StatusTooManyRequests,
			`{"code":14024,"msg":"UsageLimitExceededModelPool"}`, false
	})
	p := testPoolWith(&auth.Auth{UID: "u-14024", AccessToken: "at-14024", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up, SoftCooldown: 2 * time.Minute})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))

	st, ok := p.Status("u-14024")
	if !ok {
		t.Fatal("账号丢失")
	}
	if !st.Until.IsZero() || st.Cooling {
		t.Fatalf("14024 不得写账号级冷却: until=%v cooling=%v reason=%q", st.Until, st.Cooling, st.Reason)
	}
	if len(st.RateLimitedModels) != 1 || st.RateLimitedModels[0].Model != "glm-5.2" {
		t.Fatalf("应记录 glm-5.2 模型级冷却台账，实得 %+v", st.RateLimitedModels)
	}
	p.SetRandomSource(func(int64) int64 { return 0 })
	if got := p.PickExcludingForModel(nil, "glm-5.2"); got != nil {
		t.Fatalf("触发模型 glm-5.2 应被冷却，仍选中 %+v", got)
	}
	if got := p.PickExcludingForModel(nil, "hy3-x"); got == nil || got.UID != "u-14024" {
		t.Fatalf("其它模型应豁免 14024 模型级冷却，实得 %+v", got)
	}
}

// TestPolicyEmptyDSMLStreamEmitsErrorNoPenalty 纯孤立 DSML 闭合标签流式：
// 不发 finish_reason:stop，改发 SSE error 帧并记为失败，但绝不冷却/熔断/禁用账号。
func TestPolicyEmptyDSMLStreamEmitsErrorNoPenalty(t *testing.T) {
	sse := dsmlWireSSE(policyOrphanClose("invoke") + policyOrphanClose("parameter"))
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return http.StatusOK, sse, true
	})
	p := testPoolWith(&auth.Auth{UID: "u-dsml-s", AccessToken: "at-dsml-s", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(dsmlWireBody(true, true))))

	if rec.Code != http.StatusOK {
		t.Fatalf("流式已在首帧发出 200，实得 code=%d body=%s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	if !strings.Contains(body, upstream.ErrEmptyDSMLReply.Error()) {
		t.Fatalf("缺少 SSE error 帧: %s", body)
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("缺少 [DONE]: %s", body)
	}
	if strings.Contains(body, `"finish_reason":"stop"`) {
		t.Fatalf("纯孤立标签空回复不得发 finish_reason:stop: %s", body)
	}
	if strings.Contains(body, "\uFF5C") {
		t.Fatalf("孤立闭合标签未剥离: %s", body)
	}

	st, _ := p.Status("u-dsml-s")
	if st.Disabled {
		t.Fatalf("不得禁用账号: %+v", st)
	}
	if st.Cooling || !st.Until.IsZero() {
		t.Fatalf("不得冷却账号: %+v", st)
	}
	if st.BreakerFails != 0 || st.SoftStreak != 0 || st.SessionDeadFails != 0 {
		t.Fatalf("不得累计惩罚计数: %+v", st)
	}
	if avail := p.AvailableUIDsForModel("glm-5.2"); len(avail) != 1 || avail[0] != "u-dsml-s" {
		t.Fatalf("账号应仍可用，实得 %v", avail)
	}
}

// TestPolicyEmptyDSMLNonStream502NoPenalty 非流式纯孤立 DSML 闭合标签：502
// upstream_empty_reply，且绝不冷却/熔断/禁用账号。
func TestPolicyEmptyDSMLNonStream502NoPenalty(t *testing.T) {
	sse := dsmlWireSSE(policyOrphanClose("parameter") + "\n" + policyOrphanClose("invoke"))
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return http.StatusOK, sse, false
	})
	p := testPoolWith(&auth.Auth{UID: "u-dsml-n", AccessToken: "at-dsml-n", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(dsmlWireBody(true, false))))

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("code=%d want 502 body=%s", rec.Code, rec.Body)
	}
	assertJSONErrorCode(t, rec.Body.String(), "upstream_empty_reply")

	st, _ := p.Status("u-dsml-n")
	if st.Disabled {
		t.Fatalf("不得禁用账号: %+v", st)
	}
	if st.Cooling || !st.Until.IsZero() {
		t.Fatalf("不得冷却账号: %+v", st)
	}
	if st.BreakerFails != 0 || st.SoftStreak != 0 || st.SessionDeadFails != 0 {
		t.Fatalf("不得累计惩罚计数: %+v", st)
	}
	if avail := p.AvailableUIDsForModel("glm-5.2"); len(avail) != 1 || avail[0] != "u-dsml-n" {
		t.Fatalf("账号应仍可用，实得 %v", avail)
	}
}

// TestPolicyAuthInvalidRevokedChatChallengeDisablesImmediately P0-2：
// 聊天侧 401 的 WWW-Authenticate 明确点名 "Session has been revoked"（body 仅为
// openresty HTML），刷新又失败（12153，本身不含 revoked 字样）→ 必须立即禁用账号
// （session revoked），不能因 challenge 未传入 applyErrorPolicy 而只累计一次 NoteSessionDead。
func TestPolicyAuthInvalidRevokedChatChallengeDisablesImmediately(t *testing.T) {
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		if strings.Contains(r.URL.Path, "token/refresh") {
			return http.StatusUnauthorized, sessionDead401Body,
				http.Header{"Content-Type": []string{"application/json"}}
		}
		return http.StatusUnauthorized, gwHTML401, http.Header{
			"Content-Type":     []string{"text/html"},
			"Www-Authenticate": []string{`Bearer realm="copilot", error="invalid_token", error_description="Session has been revoked"`},
		}
	})
	p := testPoolWith(&auth.Auth{
		UID: "u-revoked-chat", AccessToken: "at-revoked-chat", RefreshToken: "rt-revoked-chat",
		ExpiresAt: time.Now().Add(2 * time.Hour).Unix(),
	})
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))

	st, _ := p.Status("u-revoked-chat")
	if !st.Disabled {
		t.Fatalf("chat 401 挑战头点名 Session has been revoked 且刷新失败：应立即禁用账号。实得 %+v (http=%d)", st, rec.Code)
	}
	if !strings.Contains(strings.ToLower(st.DisabledReason), "revoked") {
		t.Fatalf("disabled_reason=%q want 含 revoked", st.DisabledReason)
	}
	if got := p.SessionDeadFails("u-revoked-chat"); got != 0 {
		t.Fatalf("revoked 应立即禁用而非累计 session_dead 计数，实得 SessionDeadFails=%d", got)
	}
}

// 对照：刷新响应自身的 WWW-Authenticate 点名 revoked 时立即禁用（rerr 路径正常）。
func TestPolicyAuthInvalidRefreshChallengeRevokedDisablesImmediately(t *testing.T) {
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		if strings.Contains(r.URL.Path, "token/refresh") {
			return http.StatusUnauthorized, sessionDead401Body, http.Header{
				"Content-Type":     []string{"application/json"},
				"Www-Authenticate": []string{`Bearer realm="copilot", error="invalid_token", error_description="Session has been revoked"`},
			}
		}
		return http.StatusUnauthorized, gwHTML401, http.Header{
			"Content-Type":     []string{"text/html"},
			"Www-Authenticate": []string{`Bearer realm="copilot", error="invalid_token"`},
		}
	})
	p := testPoolWith(&auth.Auth{
		UID: "u-revoked-refresh", AccessToken: "at-revoked-refresh", RefreshToken: "rt-revoked-refresh",
		ExpiresAt: time.Now().Add(2 * time.Hour).Unix(),
	})
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))

	st, _ := p.Status("u-revoked-refresh")
	if !st.Disabled {
		t.Fatalf("刷新挑战头 revoked 应立即禁用，实得 %+v (http=%d)", st, rec.Code)
	}
	if !strings.Contains(strings.ToLower(st.DisabledReason), "revoked") {
		t.Fatalf("disabled_reason=%q want 含 revoked", st.DisabledReason)
	}
}

// TestPolicyKeylessCORS 免鉴权模式仅回显回环 Origin 并带 Vary: Origin；
// 外域直接 403 且不写 ACAO；有密钥时保持 `*`。
func TestPolicyKeylessCORS(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "u-cors", AccessToken: "at-cors", ExpiresAt: 9999999999})
	keyless := NewHandler(Config{Pool: p, Upstream: upstream.New()})

	t.Run("keyless_loopback_same_origin_echo", func(t *testing.T) {
		req := httptest.NewRequest("GET", "http://127.0.0.1:17963/healthz", nil)
		req.Header.Set("Origin", "http://127.0.0.1:17963")
		rec := httptest.NewRecorder()
		keyless.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://127.0.0.1:17963" {
			t.Fatalf("ACAO=%q want 回显回环 Origin", got)
		}
		if vary := strings.Join(rec.Header().Values("Vary"), ","); !strings.Contains(vary, "Origin") {
			t.Fatalf("缺少 Vary: Origin，实得 %q", vary)
		}
	})

	t.Run("keyless_loopback_alias_echo", func(t *testing.T) {
		req := httptest.NewRequest("GET", "http://127.0.0.1:17963/healthz", nil)
		req.Header.Set("Origin", "http://localhost:17963")
		rec := httptest.NewRecorder()
		keyless.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:17963" {
			t.Fatalf("ACAO=%q want 回显回环 Origin", got)
		}
		if vary := strings.Join(rec.Header().Values("Vary"), ","); !strings.Contains(vary, "Origin") {
			t.Fatalf("缺少 Vary: Origin，实得 %q", vary)
		}
	})

	t.Run("keyless_external_origin_rejected", func(t *testing.T) {
		req := httptest.NewRequest("GET", "http://127.0.0.1:17963/healthz", nil)
		req.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		keyless.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("外域 Origin code=%d want 403", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("被拒外域不得写 ACAO，实得 %q", got)
		}
	})

	t.Run("keyless_no_origin_no_acao", func(t *testing.T) {
		req := httptest.NewRequest("GET", "http://127.0.0.1:17963/healthz", nil)
		rec := httptest.NewRecorder()
		keyless.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("免鉴权无 Origin 不应回 * 或任何 ACAO，实得 %q", got)
		}
	})

	t.Run("keyed_external_origin_star", func(t *testing.T) {
		keyed := NewHandler(Config{Pool: p, Upstream: upstream.New(), APIKey: "k"})
		req := httptest.NewRequest("GET", "http://127.0.0.1:17963/healthz", nil)
		req.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		keyed.ServeHTTP(rec, req)
		if rec.Code == http.StatusForbidden {
			t.Fatalf("有密钥时不应按来源拦截: %d %s", rec.Code, rec.Body)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("有密钥时 ACAO=%q want *", got)
		}
	})
}

// TestPolicyChatPreRefreshPersistsTokenFile P0-1：请求前预刷新经 RefreshTokenIfNeeded，
// 单飞内完成 BackfillRealm + SaveAtomic（新 token 在返回前落盘）。
func TestPolicyChatPreRefreshPersistsTokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workbuddy_pre.json")
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		if strings.Contains(r.URL.Path, "token/refresh") {
			return http.StatusOK,
				`{"code":0,"data":{"accessToken":"at-new","refreshToken":"rt-new","expiresIn":3600}}`, nil
		}
		return http.StatusOK, sseOK, http.Header{"Content-Type": []string{"text/event-stream"}}
	})
	p := testPoolWith(&auth.Auth{
		UID: "u-preref", AccessToken: "at-old", RefreshToken: "rt-old",
		// 落在默认 10m 预刷新窗口内但尚未过期。
		ExpiresAt: time.Now().Add(5 * time.Minute).Unix(),
		FilePath:  path,
	})
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"stream":true}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("预刷新后 auth 文件应已落盘: %v", err)
	}
	if !strings.Contains(string(raw), "at-new") || !strings.Contains(string(raw), "rt-new") {
		t.Fatalf("落盘文件未包含新 token: %s", raw)
	}
}
