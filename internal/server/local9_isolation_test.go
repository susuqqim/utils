package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/upstream"
)

// TestAccountSwitchIsolatesSynthesizedConversationIDs verifies that for OpenAI clients
// without explicit conversation_id / X-Conversation-Request-ID (DSH/ZCode pattern):
//   - same account across turns reuses stable 32-hex X-Conversation-ID (KV-cache affinity)
//   - switching to a different account derives distinct X-Conversation-ID,
//     X-Conversation-Request-ID, and prompt_cache_key so accounts never replay each other's IDs.
func TestAccountSwitchIsolatesSynthesizedConversationIDs(t *testing.T) {
	type seen struct {
		uid     string
		convID  string
		reqID   string
		rootID  string
		b3Trace string
	}
	var mu sync.Mutex
	var calls []seen

	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			_, _ = io.ReadAll(r.Body)
			mu.Lock()
			calls = append(calls, seen{
				uid:     r.Header.Get("X-User-Id"),
				convID:  r.Header.Get("X-Conversation-ID"),
				reqID:   r.Header.Get("X-Conversation-Request-ID"),
				rootID:  r.Header.Get("X-Root-Request-ID"),
				b3Trace: r.Header.Get("X-B3-TraceId"),
			})
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sseOK)),
			}, nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}

	a1 := &auth.Auth{UID: "acct-iso-1", AccessToken: "at-1", ExpiresAt: 9999999999}
	a2 := &auth.Auth{UID: "acct-iso-2", AccessToken: "at-2", ExpiresAt: 9999999999}
	p := testPoolWith(a1, a2)
	h := NewHandler(Config{Pool: p, Upstream: up})

	turn1 := `{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"分析日志"}]}`
	turn2 := `{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"分析日志"},{"role":"assistant","content":"好的"},{"role":"user","content":"继续"}]}`

	// Pin a1 for turns 1 & 2.
	if _, err := p.PinAccount(a1.UID); err != nil {
		t.Fatalf("PinAccount(a1): %v", err)
	}
	for _, body := range []string{turn1, turn2} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("a1 status=%d body=%s", rec.Code, rec.Body.String())
		}
	}

	// Switch to a2 and send the exact same turn2 payload.
	if _, err := p.PinAccount(a2.UID); err != nil {
		t.Fatalf("PinAccount(a2): %v", err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(turn2)))
	if rec.Code != http.StatusOK {
		t.Fatalf("a2 status=%d body=%s", rec.Code, rec.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 3 {
		t.Fatalf("calls=%d want 3", len(calls))
	}
	if calls[0].uid != a1.UID || calls[1].uid != a1.UID || calls[2].uid != a2.UID {
		t.Fatalf("unexpected account routing: %+v", calls)
	}
	if calls[0].convID != calls[1].convID || len(calls[0].convID) != 32 {
		t.Errorf("same account must keep stable 32-hex X-Conversation-ID: t1=%q t2=%q", calls[0].convID, calls[1].convID)
	}
	if calls[1].convID == calls[2].convID {
		t.Errorf("switched account a2 reused a1 X-Conversation-ID=%q", calls[2].convID)
	}
	if calls[1].reqID == calls[2].reqID {
		t.Errorf("switched account a2 reused a1 X-Conversation-Request-ID=%q", calls[2].reqID)
	}
	if calls[1].rootID == calls[2].rootID || calls[1].b3Trace == calls[2].b3Trace {
		t.Errorf("switched account a2 reused a1 trace/root headers: a1=%+v a2=%+v", calls[1], calls[2])
	}
}

// TestBackgroundRevocationsTripHandlerCircuitBreaker verifies that revocations reported via
// Pool.OnSessionRevoked (e.g., from session_heartbeat or balance_refresh) feed into Handler's
// cross-request wave circuit breaker, protecting surviving accounts with HTTP 503
// session_dead_circuit_open and clearing immediately on Pool.Revive.
func TestBackgroundRevocationsTripHandlerCircuitBreaker(t *testing.T) {
	var cn3Calls, globalCalls atomic.Int32
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		switch r.Header.Get("X-User-Id") {
		case "cn3":
			cn3Calls.Add(1)
		case "g1":
			globalCalls.Add(1)
		}
		return http.StatusOK, sseOK, http.Header{"Content-Type": []string{"text/event-stream"}}
	})

	cn1 := &auth.Auth{UID: "cn1", AccessToken: "at-cn1", ExpiresAt: 9999999999}
	cn2 := &auth.Auth{UID: "cn2", AccessToken: "at-cn2", ExpiresAt: 9999999999}
	cn3 := &auth.Auth{UID: "cn3", AccessToken: "at-cn3", ExpiresAt: 9999999999}
	g1 := &auth.Auth{UID: "g1", AccessToken: "at-g1", ExpiresAt: 9999999999, Domain: "www.workbuddy.ai"}
	auth.SetGlobalEnabled(true)
	t.Cleanup(func() { auth.SetGlobalEnabled(true) })

	p := testPoolWith(cn1, cn2, cn3, g1)
	up.GlobalEnabled = true
	h := NewHandler(Config{
		Pool:                  p,
		Upstream:              up,
		GlobalEnabled:         true,
		RestrictionWaveWindow: 5 * time.Minute,
		RestrictionWaveMin:    2,
		RestrictionPause:      5 * time.Minute,
	})
	p.SetOnSessionRevoked(func(a *auth.Auth) {
		up.CloseAccountTransport(a.UID)
		h.NoteRevocation(a)
	})
	p.SetOnSessionRevived(func(a *auth.Auth) {
		up.CloseAccountTransport(a.UID)
		h.ClearRealmPause(a.Realm())
	})

	// Same account notified twice must NOT trip min=2 breaker.
	h.NoteRevocation(cn1)
	h.NoteRevocation(cn1)
	if h.realmPaused("cn") {
		t.Fatal("duplicate notification for same account must not trip min=2 breaker")
	}

	// Simulate background heartbeat revoking cn1 then cn2.
	if !p.DisableCurrentSession(cn1, "at-cn1") {
		t.Fatal("expected cn1 disable to succeed")
	}
	if h.realmPaused("cn") {
		t.Fatal("1 distinct revoked account must not trip min=2 breaker")
	}
	if !p.DisableCurrentSession(cn2, "at-cn2") {
		t.Fatal("expected cn2 disable to succeed")
	}
	if !h.realmPaused("cn") {
		t.Fatal("2 distinct revoked accounts via background path must trip cn circuit breaker")
	}

	// Surviving cn3 must receive ZERO upstream calls and client must get 503 session_dead_circuit_open + Retry-After.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503; body=%s", rec.Code, rec.Body.String())
	}
	if got := openAIErrorCode(t, rec.Body.Bytes()); got != "session_dead_circuit_open" {
		t.Fatalf("error code=%q want session_dead_circuit_open; body=%s", got, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header when circuit breaker is open")
	}
	if cn3Calls.Load() != 0 {
		t.Fatalf("cn3 should be protected (0 calls), got %d", cn3Calls.Load())
	}

	// Global realm must remain unaffected.
	recG := httptest.NewRecorder()
	h.ServeHTTP(recG, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"global:glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))
	if recG.Code != http.StatusOK || globalCalls.Load() != 1 {
		t.Fatalf("global request failed while cn paused: status=%d calls=%d body=%s", recG.Code, globalCalls.Load(), recG.Body.String())
	}

	// Reviving an account via Pool.Revive must clear the CN circuit breaker immediately.
	if !p.Revive(cn1.UID) {
		t.Fatal("expected Revive(cn1) to succeed")
	}
	if h.realmPaused("cn") {
		t.Fatal("expected Pool.Revive to clear cn circuit breaker")
	}
}
