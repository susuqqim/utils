// qa_r2_cors_bypass_test.go（QA 第 2 轮）：免鉴权 CORS 回环守卫的绕过面回归。
//
// 重点：Origin 形如 http://localhost.evil.com / http://127.0.0.1.evil.com 的
// 前缀/后缀伪装域名绝不能通过 isLoopbackOrigin（不得被回显 ACAO），也不能通过
// keylessRequestAllowed（即便请求 Host 是回环别名）。
package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/upstream"
)

func TestQA2IsLoopbackOriginRejectsSpoofedHosts(t *testing.T) {
	rejected := []string{
		"http://localhost.evil.com",
		"http://localhost.evil.com:17963",
		"http://127.0.0.1.evil.com",
		"http://127.0.0.1.evil.com:17963",
		"https://evil.com",
		"http://evil.com/localhost",
		"http://localhost:17963@evil.com",
		"http://localhost%2eevil.com",
		"http://evil.com#http://localhost",
		"http://evil.com?localhost",
		"http://0.0.0.0:17963",
		"http://127.0.0.1/",
		"null",
		"",
		"file://localhost",
		"ws://localhost:17963",
	}
	for _, o := range rejected {
		if isLoopbackOrigin(o) {
			t.Errorf("isLoopbackOrigin(%q) = true，期望 false（不得视为回环源）", o)
		}
	}

	accepted := []string{
		"http://localhost",
		"http://localhost:17963",
		"https://localhost:8443",
		"http://127.0.0.1:17963",
		"http://127.0.0.2:17963",
		"http://[::1]:17963",
		"http://localhost.",
	}
	for _, o := range accepted {
		if !isLoopbackOrigin(o) {
			t.Errorf("isLoopbackOrigin(%q) = false，期望 true", o)
		}
	}
}

func TestQA2KeylessSpoofedOriginDeniedNoACAO(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "u-qa2", AccessToken: "at-qa2", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: upstream.New()})

	for _, origin := range []string{
		"http://localhost.evil.com",
		"http://127.0.0.1.evil.com",
		"http://localhost.evil.com:17963",
		"http://127.0.0.1:17963.evil.com",
	} {
		req := httptest.NewRequest("GET", "http://127.0.0.1:17963/healthz", nil)
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("Origin=%q code=%d want 403 (body=%s)", origin, rec.Code, rec.Body)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("Origin=%q 被拒请求不得写 ACAO，实得 %q", origin, got)
		}
		if strings.Contains(rec.Body.String(), "at-qa2") {
			t.Errorf("Origin=%q 响应泄露 token", origin)
		}
	}

	// OPTIONS 预检同样不得放行/回显外域伪装 Origin。
	req := httptest.NewRequest("OPTIONS", "http://127.0.0.1:17963/v1/chat/completions", nil)
	req.Header.Set("Origin", "http://localhost.evil.com")
	req.Header.Set("Access-Control-Request-Method", "POST")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("预检伪装 Origin code=%d want 403", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("预检伪装 Origin 不得回显 ACAO，实得 %q", got)
	}
}
