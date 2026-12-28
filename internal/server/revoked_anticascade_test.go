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
)

func openAIErrorCode(t *testing.T, body []byte) string {
	t.Helper()
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("unmarshal error body %q: %v", string(body), err)
	}
	return env.Error.Code
}

// TestChatSessionRevokedStopsRotationByDefault:
// 2 healthy accounts (a1, a2); a1 returns 401 with WWW-Authenticate Session has been revoked
// and refresh returns 12153 refresh token revoked -> HTTP 401, code "session_revoked",
// a1 disabled, a2 called 0 times.
func TestChatSessionRevokedStopsRotationByDefault(t *testing.T) {
	testChatRevocation(t, "Session has been revoked", 1)
}

func TestChatExplicitReloginRequiresNoRefresh(t *testing.T) {
	testChatRevocation(t, "Session has been revoked, please login again", 0)
}

func testChatRevocation(t *testing.T, description string, wantRefresh int32) {
	t.Helper()
	var a1ChatCalls, a1RefreshCalls, a2Calls atomic.Int32
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		authz := r.Header.Get("Authorization")
		if strings.Contains(r.URL.Path, "token/refresh") {
			if strings.Contains(authz, "at-a2") {
				a2Calls.Add(1)
			} else {
				a1RefreshCalls.Add(1)
			}
			return http.StatusOK, `{"code":12153,"msg":"refresh token revoked"}`, nil
		}
		if authz == "Bearer at-a2" {
			a2Calls.Add(1)
			return http.StatusOK, sseOK, http.Header{"Content-Type": []string{"text/event-stream"}}
		}
		a1ChatCalls.Add(1)
		return http.StatusUnauthorized, gwHTML401, http.Header{
			"Content-Type":     []string{"text/html"},
			"Www-Authenticate": []string{`Bearer realm="copilot", error="invalid_token", error_description="` + description + `"`},
		}
	})

	p := testPoolWith(
		&auth.Auth{UID: "a1", AccessToken: "at-a1", RefreshToken: "rt-a1", ExpiresAt: 9999999999},
		&auth.Auth{UID: "a2", AccessToken: "at-a2", RefreshToken: "rt-a2", ExpiresAt: 9999999999},
	)
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d want 401; body=%s", rec.Code, rec.Body.String())
	}
	if code := openAIErrorCode(t, rec.Body.Bytes()); code != "session_revoked" {
		t.Fatalf("error.code=%q want %q; body=%s", code, "session_revoked", rec.Body.String())
	}
	st1, ok := p.Status("a1")
	if !ok || !st1.Disabled {
		t.Fatalf("a1 should be disabled, got ok=%v st=%+v", ok, st1)
	}
	if a1ChatCalls.Load() != 1 || a1RefreshCalls.Load() != wantRefresh {
		t.Fatalf("expected a1 chat=1 refresh=%d, got chat=%d refresh=%d", wantRefresh, a1ChatCalls.Load(), a1RefreshCalls.Load())
	}
	if got := a2Calls.Load(); got != 0 {
		t.Fatalf("a2 should not be called when RevokedRotateMax=0, got %d calls", got)
	}
}

// TestChatSessionRevokedRotatesWhenConfigured:
// RevokedRotateMax=1 allows 1 rotation to a2 and returns 200;
// when a2 is also revoked, stops after hitting RevokedRotateMax without touching a3.
func TestChatSessionRevokedRotatesWhenConfigured(t *testing.T) {
	t.Run("rotates_once_to_healthy_a2", func(t *testing.T) {
		var a2Calls atomic.Int32
		up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
			if strings.Contains(r.URL.Path, "token/refresh") {
				return http.StatusOK, `{"code":12153,"msg":"refresh token revoked"}`, nil
			}
			if r.Header.Get("Authorization") == "Bearer at-a2" {
				a2Calls.Add(1)
				return http.StatusOK, sseOK, http.Header{"Content-Type": []string{"text/event-stream"}}
			}
			return http.StatusUnauthorized, gwHTML401, http.Header{
				"Content-Type":     []string{"text/html"},
				"Www-Authenticate": []string{`Bearer realm="copilot", error="invalid_token", error_description="Session has been revoked"`},
			}
		})

		p := testPoolWith(
			&auth.Auth{UID: "a1", AccessToken: "at-a1", RefreshToken: "rt-a1", ExpiresAt: 9999999999},
			&auth.Auth{UID: "a2", AccessToken: "at-a2", RefreshToken: "rt-a2", ExpiresAt: 9999999999},
		)
		h := NewHandler(Config{
			Pool:             p,
			Upstream:         up,
			RevokedRotateMax: 1,
		})

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))

		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d want 200; body=%s", rec.Code, rec.Body.String())
		}
		if a2Calls.Load() != 1 {
			t.Fatalf("expected a2 called once, got %d", a2Calls.Load())
		}
		st1, _ := p.Status("a1")
		if !st1.Disabled {
			t.Fatalf("a1 should be disabled, got %+v", st1)
		}
	})

	t.Run("stops_after_hitting_revoked_rotate_max", func(t *testing.T) {
		var a1Calls, a2Calls, a3Calls atomic.Int32
		up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
			if strings.Contains(r.URL.Path, "token/refresh") {
				return http.StatusOK, `{"code":12153,"msg":"refresh token revoked"}`, nil
			}
			switch r.Header.Get("Authorization") {
			case "Bearer at-a1":
				a1Calls.Add(1)
			case "Bearer at-a2":
				a2Calls.Add(1)
			case "Bearer at-a3":
				a3Calls.Add(1)
				return http.StatusOK, sseOK, http.Header{"Content-Type": []string{"text/event-stream"}}
			}
			return http.StatusUnauthorized, gwHTML401, http.Header{
				"Content-Type":     []string{"text/html"},
				"Www-Authenticate": []string{`Bearer realm="copilot", error="invalid_token", error_description="Session has been revoked"`},
			}
		})

		p := testPoolWith(
			&auth.Auth{UID: "a1", AccessToken: "at-a1", RefreshToken: "rt-a1", ExpiresAt: 9999999999},
			&auth.Auth{UID: "a2", AccessToken: "at-a2", RefreshToken: "rt-a2", ExpiresAt: 9999999999},
			&auth.Auth{UID: "a3", AccessToken: "at-a3", RefreshToken: "rt-a3", ExpiresAt: 9999999999},
		)
		h := NewHandler(Config{
			Pool:               p,
			Upstream:           up,
			RevokedRotateMax:   1,
			RestrictionWaveMin: 10, // isolate RevokedRotateMax stop from realm wave pause
		})

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))

		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status=%d want 401; body=%s", rec.Code, rec.Body.String())
		}
		if code := openAIErrorCode(t, rec.Body.Bytes()); code != "session_revoked" {
			t.Fatalf("error.code=%q want %q", code, "session_revoked")
		}
		if a1Calls.Load() != 1 || a2Calls.Load() != 1 {
			t.Fatalf("expected a1=1 a2=1, got a1=%d a2=%d", a1Calls.Load(), a2Calls.Load())
		}
		if a3Calls.Load() != 0 {
			t.Fatalf("a3 should not be called after RevokedRotateMax=1 exhausted, got %d", a3Calls.Load())
		}
		if st1, _ := p.Status("a1"); !st1.Disabled {
			t.Fatalf("a1 should be disabled")
		}
		if st2, _ := p.Status("a2"); !st2.Disabled {
			t.Fatalf("a2 should be disabled")
		}
	})
}

// TestSessionRevokedWavePausesRealm:
// 2 revoked accounts in "cn" within window -> h.realmPaused("cn") == true,
// subsequent "cn" request does not call upstream, while "global" is unaffected.
func TestSessionRevokedWavePausesRealm(t *testing.T) {
	var cn3Calls, globalCalls atomic.Int32
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		if strings.Contains(r.URL.Path, "token/refresh") {
			return http.StatusOK, `{"code":12153,"msg":"refresh token revoked"}`, nil
		}
		switch r.Header.Get("Authorization") {
		case "Bearer at-cn1", "Bearer at-cn2":
			return http.StatusUnauthorized, gwHTML401, http.Header{
				"Content-Type":     []string{"text/html"},
				"Www-Authenticate": []string{`Bearer realm="copilot", error="invalid_token", error_description="Session has been revoked"`},
			}
		case "Bearer at-cn3":
			cn3Calls.Add(1)
			return http.StatusOK, sseOK, http.Header{"Content-Type": []string{"text/event-stream"}}
		case "Bearer at-gl1":
			globalCalls.Add(1)
			return http.StatusOK, sseOK, http.Header{"Content-Type": []string{"text/event-stream"}}
		default:
			t.Errorf("unexpected auth header: %q", r.Header.Get("Authorization"))
			return http.StatusInternalServerError, `{}`, nil
		}
	})
	up.ChatBaseGlobal = "https://fake-global.example"
	up.BillingBaseGlobal = "https://fake-global.example"
	up.GlobalEnabled = true

	auth.SetGlobalEnabled(true)
	t.Cleanup(func() { auth.SetGlobalEnabled(true) })

	p := testPoolWith(
		&auth.Auth{UID: "cn1", Domain: "www.codebuddy.cn", AccessToken: "at-cn1", RefreshToken: "rt-cn1", ExpiresAt: 9999999999},
		&auth.Auth{UID: "cn2", Domain: "www.codebuddy.cn", AccessToken: "at-cn2", RefreshToken: "rt-cn2", ExpiresAt: 9999999999},
		&auth.Auth{UID: "cn3", Domain: "www.codebuddy.cn", AccessToken: "at-cn3", RefreshToken: "rt-cn3", ExpiresAt: 9999999999},
		&auth.Auth{UID: "gl1", Domain: "www.workbuddy.ai", AccessToken: "at-gl1", RefreshToken: "rt-gl1", ExpiresAt: 9999999999},
	)
	h := NewHandler(Config{
		Pool:                  p,
		Upstream:              up,
		GlobalEnabled:         true,
		RevokedRotateMax:      0,
		RestrictionWaveWindow: 15 * time.Minute,
		RestrictionWaveMin:    2,
		RestrictionPause:      15 * time.Minute,
	})

	// Request 1 hits cn1 (revoked #1)
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"r1"}]}`)))
	if rec1.Code != http.StatusUnauthorized {
		t.Fatalf("req1 status=%d want 401", rec1.Code)
	}
	if h.realmPaused("cn") {
		t.Fatal("cn should not be paused after only 1 revocation")
	}

	// Request 2 hits cn2 (revoked #2) -> triggers wave pause for cn
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"r2"}]}`)))
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("req2 status=%d want 401", rec2.Code)
	}
	if !h.realmPaused("cn") {
		t.Fatal("cn should be paused after 2 revocations within window")
	}
	if h.realmPaused("global") {
		t.Fatal("global realm must not be paused by cn revocations")
	}

	// Request 3 in cn: must not call upstream (cn3 stays at 0 calls)
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"r3"}]}`)))
	if rec3.Code != http.StatusServiceUnavailable {
		t.Fatalf("req3 (paused cn) status=%d want 503; body=%s", rec3.Code, rec3.Body.String())
	}
	if cn3Calls.Load() != 0 {
		t.Fatalf("cn3 should not be called while cn is paused, got %d", cn3Calls.Load())
	}

	// Request 4 in global: unaffected and succeeds
	rec4 := httptest.NewRecorder()
	h.ServeHTTP(rec4, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"global:glm-5.2","messages":[{"role":"user","content":"r4"}]}`)))
	if rec4.Code != http.StatusOK {
		t.Fatalf("req4 (global) status=%d want 200; body=%s", rec4.Code, rec4.Body.String())
	}
	if globalCalls.Load() != 1 {
		t.Fatalf("expected global account called once, got %d", globalCalls.Load())
	}
}

// TestChatRefresh401SuccessStillAllowsRequest:
// Control test — 401 where RefreshAfter401 succeeds does NOT trigger anti-cascade stop or revocation wave.
func TestChatRefresh401SuccessStillAllowsRequest(t *testing.T) {
	var a2Calls, refreshCalls atomic.Int32
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		if strings.Contains(r.URL.Path, "token/refresh") {
			refreshCalls.Add(1)
			return http.StatusOK, `{"code":0,"data":{"accessToken":"at-a1-new","refreshToken":"rt-a1-new","expiresAt":9999999999}}`, nil
		}
		if r.Header.Get("Authorization") == "Bearer at-a2" {
			a2Calls.Add(1)
			return http.StatusOK, sseOK, http.Header{"Content-Type": []string{"text/event-stream"}}
		}
		return http.StatusUnauthorized, gwHTML401, http.Header{
			"Content-Type":     []string{"text/html"},
			"Www-Authenticate": []string{`Bearer realm="copilot", error="invalid_token", error_description="Session has been revoked"`},
		}
	})

	p := testPoolWith(
		&auth.Auth{UID: "a1", AccessToken: "at-a1", RefreshToken: "rt-a1", ExpiresAt: 9999999999},
		&auth.Auth{UID: "a2", AccessToken: "at-a2", RefreshToken: "rt-a2", ExpiresAt: 9999999999},
	)
	h := NewHandler(Config{
		Pool:               p,
		Upstream:           up,
		RevokedRotateMax:   0,
		RestrictionWaveMin: 1, // even min=1 must not pause when refresh succeeds
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200 (refresh succeeded so rotation should continue); body=%s", rec.Code, rec.Body.String())
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("expected 1 refresh call, got %d", refreshCalls.Load())
	}
	if a2Calls.Load() != 1 {
		t.Fatalf("expected rotation to a2 after successful refresh on a1, got a2Calls=%d", a2Calls.Load())
	}
	st1, _ := p.Status("a1")
	if st1.Disabled {
		t.Fatalf("a1 must not be disabled when RefreshAfter401 succeeded, got %+v", st1)
	}
	if h.realmPaused("cn") {
		t.Fatal("cn must not be paused when RefreshAfter401 succeeded")
	}
}

// TestPreRequestRefreshRevokedStopsRotation:
// NeedsRefresh is true and RefreshTokenIfNeeded returns 12153 refresh token revoked ->
// immediately disables a1, returns 401 session_revoked, and a2 is called 0 times.
func TestPreRequestRefreshRevokedStopsRotation(t *testing.T) {
	var a1RefreshCalls, a2Calls, chatCalls atomic.Int32
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		if strings.Contains(r.URL.Path, "token/refresh") {
			if strings.Contains(r.Header.Get("Authorization"), "at-a2") {
				a2Calls.Add(1)
			} else {
				a1RefreshCalls.Add(1)
			}
			return http.StatusOK, `{"code":12153,"msg":"refresh token revoked"}`, nil
		}
		chatCalls.Add(1)
		if r.Header.Get("Authorization") == "Bearer at-a2" {
			a2Calls.Add(1)
		}
		return http.StatusOK, sseOK, http.Header{"Content-Type": []string{"text/event-stream"}}
	})

	p := testPoolWith(
		// ExpiresAt in the past -> NeedsRefresh(RefreshSkew) is true.
		&auth.Auth{UID: "a1", AccessToken: "at-a1", RefreshToken: "rt-a1", ExpiresAt: time.Now().Add(-time.Minute).Unix()},
		&auth.Auth{UID: "a2", AccessToken: "at-a2", RefreshToken: "rt-a2", ExpiresAt: 9999999999},
	)
	h := NewHandler(Config{
		Pool:             p,
		Upstream:         up,
		RevokedRotateMax: 0,
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d want 401; body=%s", rec.Code, rec.Body.String())
	}
	if code := openAIErrorCode(t, rec.Body.Bytes()); code != "session_revoked" {
		t.Fatalf("error.code=%q want %q; body=%s", code, "session_revoked", rec.Body.String())
	}
	st1, ok := p.Status("a1")
	if !ok || !st1.Disabled {
		t.Fatalf("a1 should be disabled, got ok=%v st=%+v", ok, st1)
	}
	if a1RefreshCalls.Load() != 1 {
		t.Fatalf("expected 1 pre-request refresh call for a1, got %d", a1RefreshCalls.Load())
	}
	if chatCalls.Load() != 0 {
		t.Fatalf("expected 0 chat calls, got %d", chatCalls.Load())
	}
	if a2Calls.Load() != 0 {
		t.Fatalf("a2 should be called 0 times, got %d", a2Calls.Load())
	}
}

func TestLateChatRevocationPreservesNewLogin(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "a1", AccessToken: "at-old", RefreshToken: "rt-old", ExpiresAt: 9999999999})
	var calls atomic.Int32
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		calls.Add(1)
		p.Add(&auth.Auth{UID: "a1", AccessToken: "at-current", RefreshToken: "rt-current", ExpiresAt: 9999999999})
		return http.StatusUnauthorized, gwHTML401, http.Header{
			"Www-Authenticate": []string{`Bearer error="invalid_token", error_description="Session has been revoked, please login again"`},
		}
	})
	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))
	st, _ := p.Status("a1")
	if st.Disabled || calls.Load() != 1 || rec.Code != 401 || p.AuthByUID("a1").AccessTokenValue() != "at-current" {
		t.Fatalf("disabled=%v calls=%d status=%d", st.Disabled, calls.Load(), rec.Code)
	}
}
