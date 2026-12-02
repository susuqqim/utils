// chat_renew_dead_test.go 钉住聊天路径的两条「不可续期」语义：
//   - 请求前预刷新遇 12153 时，若 AT 仍在有效期内且聊天侧从未实证 401，
//     只标不可续期并用现有 AT 继续出流量（不禁用、不换号）；
//   - 聊天实打 401 且刷新返 12153 时，必须累计 SessionDeadFails ——
//     否则后续保活/余额会拿「AT 未过期」谎报可用，把死号一直留在池里。
package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/upstream"
)

const sessionDead401Body = `{"code":12153,"msg":"Offline user session not found"}`

// TestChatPreRefreshRenewDeadKeepsServing 预刷新（NeedsRefresh 窗口内）遇 RT 已死、
// 但 AT 尚未过期 → 记不可续期，本次请求仍用现有 AT 正常返回 200。
func TestChatPreRefreshRenewDeadKeepsServing(t *testing.T) {
	var chatCalls atomic.Int32
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		if strings.Contains(r.URL.Path, "token/refresh") {
			return http.StatusUnauthorized, sessionDead401Body,
				http.Header{"Content-Type": []string{"application/json"}}
		}
		chatCalls.Add(1)
		return http.StatusOK, sseOK, http.Header{"Content-Type": []string{"text/event-stream"}}
	})
	p := testPoolWith(&auth.Auth{
		UID:          "u1",
		AccessToken:  "at1",
		RefreshToken: "rt1",
		// 5 分钟后过期 → 落在默认 10m 预刷新窗口内，但此刻仍未过期（NeedsRefresh(0)==false）。
		ExpiresAt: time.Now().Add(5 * time.Minute).Unix(),
	})
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))

	if rec.Code != http.StatusOK {
		t.Fatalf("AT 仍有效时应继续服务：status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := chatCalls.Load(); got != 1 {
		t.Fatalf("chat 上游调用=%d want 1（不得因 RT 死而换号/放弃）", got)
	}
	st, _ := p.Status("u1")
	if st.Disabled {
		t.Fatalf("AT 仍有效的号不得禁用: %+v", st)
	}
	if !st.RenewDead {
		t.Fatalf("应标记不可续期供面板提示: %+v", st)
	}
	if got := p.SessionDeadFails("u1"); got != 0 {
		t.Fatalf("SessionDeadFails=%d want 0（未经聊天实证不得累计）", got)
	}
}

// TestChatPreRefreshRenewDeadExpiredDisables AT 已过期时不能拿「不可续期」当免死金牌：
// 仍走既有禁用+换号路径，且请求不会打到 chat。
func TestChatPreRefreshRenewDeadExpiredDisables(t *testing.T) {
	var chatCalls atomic.Int32
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		if strings.Contains(r.URL.Path, "token/refresh") {
			return http.StatusUnauthorized, sessionDead401Body,
				http.Header{"Content-Type": []string{"application/json"}}
		}
		chatCalls.Add(1)
		return http.StatusOK, sseOK, http.Header{"Content-Type": []string{"text/event-stream"}}
	})
	p := testPoolWith(&auth.Auth{
		UID: "u1", AccessToken: "at1", RefreshToken: "rt1",
		ExpiresAt: time.Now().Add(-time.Minute).Unix(), // 已过期
	})
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))

	if got := chatCalls.Load(); got != 0 {
		t.Fatalf("AT 已过期时不得发 chat：calls=%d want 0", got)
	}
	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Fatalf("AT 已过期 + RT 已死应禁用: %+v", st)
	}
	if st.DisabledReason != "refresh session dead" {
		t.Fatalf("disabled_reason=%q want refresh session dead", st.DisabledReason)
	}
	if st.RenewDead {
		t.Fatalf("已禁用的号无需再标不可续期: %+v", st)
	}
	// 池内无可用号 → 503（唯一可重试终态）。
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503", rec.Code)
	}
}

// TestChat401RefreshSessionDeadCounts 聊天实打 401（invalid_token）+ 刷新返 12153
// → SessionDeadFails 累计（让保活/余额不再谎报可用），达到阈值才禁用。
func TestChat401RefreshSessionDeadCounts(t *testing.T) {
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		if strings.Contains(r.URL.Path, "token/refresh") {
			return http.StatusUnauthorized, sessionDead401Body,
				http.Header{"Content-Type": []string{"application/json"}}
		}
		return http.StatusUnauthorized, gwHTML401, http.Header{
			"Content-Type":     []string{"text/html"},
			"Www-Authenticate": []string{`Bearer realm="copilot", error="invalid_token"`},
		}
	})
	p := testPoolWith(&auth.Auth{
		UID: "u1", AccessToken: "at1", RefreshToken: "rt1",
		ExpiresAt: time.Now().Add(2 * time.Hour).Unix(), // AT 名义上仍有效
	})
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))

	if got := p.SessionDeadFails("u1"); got != 1 {
		t.Fatalf("SessionDeadFails=%d want 1（聊天实证 401 + 刷新 session dead 必须累计）", got)
	}
	if st, _ := p.Status("u1"); st.Disabled {
		t.Fatalf("首次实证不应立即禁用（连续计数语义）: %+v", st)
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503", rec.Code)
	}
}

// TestChat401RefreshSuccessKeepsAccount 401 后刷新成功 → 账号留在池内（既有语义不回退），
// 且不得累计 session dead。
func TestChat401RefreshSuccessKeepsAccount(t *testing.T) {
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		if strings.Contains(r.URL.Path, "token/refresh") {
			body, _ := json.Marshal(map[string]any{
				"code": 0,
				"data": map[string]any{"accessToken": "at2", "refreshToken": "rt2", "expiresIn": 3600},
			})
			return http.StatusOK, string(body), http.Header{"Content-Type": []string{"application/json"}}
		}
		return http.StatusUnauthorized, gwHTML401, http.Header{
			"Content-Type":     []string{"text/html"},
			"Www-Authenticate": []string{`Bearer realm="copilot", error="invalid_token"`},
		}
	})
	p := testPoolWith(&auth.Auth{
		UID: "u1", AccessToken: "at1", RefreshToken: "rt1",
		ExpiresAt: time.Now().Add(2 * time.Hour).Unix(),
	})
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))

	if st, _ := p.Status("u1"); st.Disabled {
		t.Fatalf("刷新成功不得停用账号: %+v", st)
	}
	if got := p.SessionDeadFails("u1"); got != 0 {
		t.Fatalf("刷新成功不应累计 session dead: got %d", got)
	}
	if got := p.AuthByUID("u1").AccessTokenValue(); got != "at2" {
		t.Fatalf("AccessToken=%q want at2（应换新）", got)
	}
	_ = rec
}

// 编译期确认 upstream 包的判定函数被本文件覆盖（防止签名漂移后测试悄悄失去意义）。
var _ = upstream.SessionDeadButUsable
