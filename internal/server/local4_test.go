package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/session"
)

func scopedTestBody(first, middle string) string {
	return fmt.Sprintf(`{"model":"glm-5.2","messages":[{"role":"user","content":%q},{"role":"user","content":%q},{"role":"user","content":"same reminder"}]}`, first, middle)
}

func TestScopedTurnIsolationAndToolContinuation(t *testing.T) {
	first := scopedTestBody("task A", "one")
	want := turnRequestIDForBody(t, first)
	for _, other := range []string{scopedTestBody("task B", "one"), scopedTestBody("task A", "two")} {
		if turnRequestIDForBody(t, other) == want {
			t.Fatal("different user history shared a turn ID")
		}
	}
	withTool := strings.TrimSuffix(first, "]}") + `,{"role":"assistant","content":"reading"},{"role":"tool","content":"done","tool_call_id":"call_1"}]}`
	if turnRequestIDForBody(t, withTool) != want {
		t.Fatal("tool result split one turn into two")
	}
}

func local4Chat(h *Handler, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	return rec
}

func local4Fixture() (*pool.Pool, *session.Router) {
	p := testPoolWith(&auth.Auth{UID: "a1", AccessToken: "test-one", ExpiresAt: 9999999999},
		&auth.Auth{UID: "a2", AccessToken: "test-two", ExpiresAt: 9999999999})
	p.SetSchedulePolicy(pool.SchedulePolicy{ChunkQuotaCredits: 25})
	sess := session.New(session.Config{Available: p.AvailableUIDs})
	return p, sess
}

func TestBusyAccountOverflowsToIdleHealthyAccount(t *testing.T) {
	for _, chunkCredits := range []float64{25, 0} {
		t.Run(fmt.Sprintf("chunk=%.0f", chunkCredits), func(t *testing.T) {
			p, sess := local4Fixture()
			p.SetSchedulePolicy(pool.SchedulePolicy{ChunkQuotaCredits: chunkCredits})
			p.SetMaxInFlight(1)
			body := scopedTestBody("A", "1")
			key := session.ConversationFingerprint([]byte(body))
			sess.Bind(key, "a1")
			if !p.Acquire("a1") {
				t.Fatal("cannot simulate a busy account")
			}
			defer p.Release("a1")
			var hitA2 atomic.Int32
			up := newFakeUpstream(t, func(authz string) (int, string, bool) {
				if authz == "Bearer test-two" {
					hitA2.Add(1)
				}
				return 200, sseOK, true
			})
			h := NewHandler(Config{Pool: p, Session: sess, Upstream: up})
			rec := local4Chat(h, body)
			if rec.Code != 200 || hitA2.Load() != 1 {
				t.Fatalf("busy bound account must overflow to idle a2, status=%d hitA2=%d body=%s", rec.Code, hitA2.Load(), rec.Body.String())
			}
			// Sticky binding should converge to the account that succeeded.
			if uid, ok := sess.Bound(key); !ok || uid != "a2" {
				t.Fatalf("sticky binding should converge to a2, got uid=%q ok=%v", uid, ok)
			}
		})
	}
}

func TestExplicitRevocationRespectsRevokedRotateMax(t *testing.T) {
	p, sess := local4Fixture()
	p.SetRandomSource(func(n int64) int64 { return 0 })
	body := scopedTestBody("rotate", "1")
	var a1Calls, a2Calls, refreshes atomic.Int32
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		if strings.Contains(r.URL.Path, "token/refresh") {
			refreshes.Add(1)
			return 401, "refresh token revoked", nil
		}
		if r.Header.Get("Authorization") == "Bearer test-one" {
			a1Calls.Add(1)
			return 401, gwHTML401, http.Header{"Www-Authenticate": {`Bearer error="invalid_token", error_description="Session has been revoked, please login again"`}}
		}
		a2Calls.Add(1)
		return 200, sseOK, http.Header{"Content-Type": {"text/event-stream"}}
	})
	h := NewHandler(Config{Pool: p, Session: sess, Upstream: up, DistinguishUpstreamAuth: true, RevokedRotateMax: 1})
	rec := local4Chat(h, body)
	if rec.Code != 200 || a1Calls.Load() != 1 || a2Calls.Load() != 1 || refreshes.Load() != 0 {
		t.Fatalf("expected rotate to healthy a2 with 0 refreshes: status=%d a1=%d a2=%d ref=%d", rec.Code, a1Calls.Load(), a2Calls.Load(), refreshes.Load())
	}
	if st, _ := p.Status("a1"); !st.Disabled {
		t.Fatalf("revoked a1 must be disabled")
	}
	if len(h.stoppedTurns) != 0 {
		t.Fatalf("rotated successful turn must not remain blocked in stoppedTurns")
	}
}

func TestRevokedRetryIsolationAndRelogin(t *testing.T) {
	p, sess := local4Fixture()
	body := scopedTestBody("A", "1")
	key := session.ConversationFingerprint([]byte(body))
	sess.Bind(key, "a1")
	old := p.AuthByUID("a1")
	var calls atomic.Int32
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		if calls.Add(1) == 1 {
			return 401, gwHTML401, http.Header{"Www-Authenticate": {`Bearer error="invalid_token", error_description="Session has been revoked, please login again"`}}
		}
		return 200, sseOK, http.Header{"Content-Type": {"text/event-stream"}}
	})
	h := NewHandler(Config{Pool: p, Session: sess, Upstream: up, DistinguishUpstreamAuth: true})
	for _, retry := range []string{body, body, strings.TrimSuffix(body, "]}") + `,{"role":"assistant","content":"tool"}]}`} {
		rec := local4Chat(h, retry)
		if rec.Code != 424 || rec.Header().Get("X-Should-Retry") != "false" || openAIErrorCode(t, rec.Body.Bytes()) != "session_revoked" || calls.Load() != 1 {
			t.Fatalf("revoked status=%d calls=%d", rec.Code, calls.Load())
		}
	}
	h.noteUpstreamSuccess(old, key)
	if _, ok := sess.Bound(key); ok {
		t.Fatal("late success rebound revoked login")
	}
	if rec := local4Chat(h, scopedTestBody("B", "1")); rec.Code != 200 || calls.Load() != 2 {
		t.Fatalf("unrelated task status=%d calls=%d", rec.Code, calls.Load())
	}
	p.Add(&auth.Auth{UID: "a1", AccessToken: "replaced", ExpiresAt: 9999999999})
	p.ReviveDisabled("a1")
	sess.Bind(key, "a1")
	if rec := local4Chat(h, body); rec.Code != 200 || calls.Load() != 3 || len(h.stoppedTurns) != 0 {
		t.Fatalf("relogin status=%d calls=%d", rec.Code, calls.Load())
	}
}

func TestTwoInflightRevocationsGuardBothTurnsAndCountOnce(t *testing.T) {
	p, sess := local4Fixture()
	p.SetMaxInFlight(2)
	bodies := []string{scopedTestBody("A", "1"), scopedTestBody("B", "1")}
	for _, b := range bodies {
		sess.Bind(session.ConversationFingerprint([]byte(b)), "a1")
	}
	var calls atomic.Int32
	both := make(chan struct{})
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		if calls.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
		case <-time.After(3 * time.Second):
			t.Error("did not overlap requests")
		}
		return 401, gwHTML401, http.Header{"Www-Authenticate": {`Bearer error="invalid_token", error_description="Session has been revoked, please login again"`}}
	})
	h := NewHandler(Config{Pool: p, Session: sess, Upstream: up, DistinguishUpstreamAuth: true})
	results := make(chan int, 2)
	for _, b := range bodies {
		go func(body string) { results <- local4Chat(h, body).Code }(b)
	}
	for range bodies {
		if code := <-results; code != 424 {
			t.Errorf("first status=%d", code)
		}
	}
	for _, b := range bodies {
		if rec := local4Chat(h, b); rec.Code != 424 {
			t.Errorf("repeat status=%d", rec.Code)
		}
	}
	if calls.Load() != 2 || h.realmPaused(p.AuthByUID("a1").Realm()) || len(h.stoppedTurns) != 2 {
		t.Fatalf("calls=%d guarded turns=%d", calls.Load(), len(h.stoppedTurns))
	}
}

func TestRevocationInErrorFrame(t *testing.T) {
	const frame = "data: {\"error\":{\"message\":\"Session has been revoked, please login again\"}}\n\ndata: [DONE]\n\n"
	for _, stream := range []bool{false, true} {
		for _, relogin := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/relogin=%t", stream, relogin), func(t *testing.T) {
				p, sess := local4Fixture()
				body := strings.Replace(scopedTestBody("X", "Y"), "{", fmt.Sprintf(`{"stream":%t,`, stream), 1)
				sess.Bind(session.ConversationFingerprint([]byte(body)), "a1")
				var calls atomic.Int32
				up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
					calls.Add(1)
					if relogin {
						p.Add(&auth.Auth{UID: "a1", AccessToken: "new", ExpiresAt: 9999999999})
					}
					return 200, frame, http.Header{"Content-Type": {"text/event-stream"}}
				})
				h := NewHandler(Config{Pool: p, Session: sess, Upstream: up, DistinguishUpstreamAuth: true})
				rec := local4Chat(h, body)
				st, _ := p.Status("a1")
				if st.Disabled == relogin || (!stream && rec.Code != 424) {
					t.Fatalf("disabled=%v status=%d", st.Disabled, rec.Code)
				}
				if !relogin {
					if rr := local4Chat(h, body); rr.Code != 424 || calls.Load() != 1 {
						t.Fatalf("retry status=%d calls=%d", rr.Code, calls.Load())
					}
				} else if len(h.stoppedTurns) != 0 {
					t.Fatal("late frame blocked new login")
				}
			})
		}
	}
	if frameRequiresLogin(`{"error":{"message":"busy"},"prompt":"Session has been revoked, please login again"}`) {
		t.Fatal("unrelated text triggered protection")
	}
}

func TestRevokedGuardExpiresAndStaysBounded(t *testing.T) {
	p, _ := local4Fixture()
	h := NewHandler(Config{Pool: p})
	for i := 0; i < 300; i++ {
		h.rememberRevoked(retryTurnKey("cn", "group", fmt.Sprint(i), nil), "removed")
	}
	if len(h.stoppedTurns) != 256 {
		t.Fatalf("cache size %d", len(h.stoppedTurns))
	}
	k := retryTurnKey("cn", "group", "299", nil)
	if h.rejectStoppedTurn(httptest.NewRecorder(), k) == 0 {
		t.Fatal("removing account cleared retry guard")
	}
	h.stoppedTurns[k] = stoppedTurn{uid: "removed", until: time.Now().Add(-time.Second)}
	if h.rejectStoppedTurn(httptest.NewRecorder(), k) != 0 {
		t.Fatal("expired retry guard")
	}
}

func TestTransientRefreshNeverDisablesOrFansOut(t *testing.T) {
	for _, status := range []int{0, 408, 429, 502, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			p, sess := local4Fixture()
			a := p.AuthByUID("a1")
			a.RefreshToken = "test-refresh"
			body := scopedTestBody("transient", "1")
			sess.Bind(session.ConversationFingerprint([]byte(body)), "a1")
			var chat, refresh, other atomic.Int32
			up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
				if strings.Contains(r.URL.Path, "token/refresh") {
					refresh.Add(1)
					return status, "temporarily unavailable", nil
				}
				if r.Header.Get("Authorization") != "Bearer test-one" {
					other.Add(1)
					return 200, sseOK, http.Header{"Content-Type": {"text/event-stream"}}
				}
				chat.Add(1)
				return 401, gwHTML401, http.Header{"Www-Authenticate": {`Bearer error="invalid_token"`}}
			})
			if status == 0 {
				base := up.HTTP.Transport
				up.HTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if strings.Contains(r.URL.Path, "token/refresh") {
						refresh.Add(1)
						if tr := httptrace.ContextClientTrace(r.Context()); tr != nil && tr.WroteRequest != nil {
							tr.WroteRequest(httptrace.WroteRequestInfo{})
						}
						return nil, context.DeadlineExceeded
					}
					return base.RoundTrip(r)
				})
			}
			h := NewHandler(Config{Pool: p, Session: sess, Upstream: up, DistinguishUpstreamAuth: true})
			rec := local4Chat(h, body)
			st, _ := p.Status("a1")
			if st.Disabled || chat.Load() != 1 || refresh.Load() != 1 || other.Load() != 0 || rec.Code != 503 || openAIErrorCode(t, rec.Body.Bytes()) != "upstream_refresh_unavailable" || rec.Header().Get("Retry-After") != "30" {
				t.Fatalf("disabled=%v chat=%d refresh=%d other=%d code=%d", st.Disabled, chat.Load(), refresh.Load(), other.Load(), rec.Code)
			}
			retry := local4Chat(h, body)
			if retry.Code != 503 || openAIErrorCode(t, retry.Body.Bytes()) != "upstream_refresh_unavailable" || chat.Load() != 1 || refresh.Load() != 1 || other.Load() != 0 {
				t.Fatalf("duplicate retry escaped, code=%d chat=%d refresh=%d other=%d", retry.Code, chat.Load(), refresh.Load(), other.Load())
			}
		})
	}
}

func TestReloginDuringRefreshDoesNotCountAsRevocation(t *testing.T) {
	p, sess := local4Fixture()
	a := p.AuthByUID("a1")
	a.RefreshToken = "test-refresh"
	body := scopedTestBody("login", "1")
	sess.Bind(session.ConversationFingerprint([]byte(body)), "a1")
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		if strings.Contains(r.URL.Path, "token/refresh") {
			p.Add(&auth.Auth{UID: "a1", AccessToken: "replaced", ExpiresAt: 9999999999})
			return 401, "refresh token revoked", nil
		}
		return 401, gwHTML401, http.Header{"Www-Authenticate": {`Bearer error="invalid_token"`}}
	})
	h := NewHandler(Config{Pool: p, Session: sess, Upstream: up, DistinguishUpstreamAuth: true, RestrictionWaveMin: 1})
	rec := local4Chat(h, body)
	st, _ := p.Status("a1")
	if st.Disabled || h.realmPaused(a.Realm()) || len(h.stoppedTurns) != 0 || rec.Code != 424 || openAIErrorCode(t, rec.Body.Bytes()) != "stale_upstream_session" {
		t.Fatalf("disabled=%v paused=%v code=%d", st.Disabled, h.realmPaused(a.Realm()), rec.Code)
	}
}

func TestPreRefreshFailureStopsTurn(t *testing.T) {
	p, sess := local4Fixture()
	a := p.AuthByUID("a1")
	a.RefreshToken = "test-refresh"
	a.ExpiresAt = time.Now().Add(-time.Minute).Unix()
	body := scopedTestBody("pre", "refresh")
	sess.Bind(session.ConversationFingerprint([]byte(body)), "a1")
	var calls atomic.Int32
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		calls.Add(1)
		if !strings.Contains(r.URL.Path, "token/refresh") {
			t.Error("chat escaped after refresh failure")
		}
		return 503, "overload", nil
	})
	h := NewHandler(Config{Pool: p, Session: sess, Upstream: up, DistinguishUpstreamAuth: true})
	for i := 0; i < 2; i++ {
		rec := local4Chat(h, body)
		st, _ := p.Status("a1")
		if rec.Code != 503 || openAIErrorCode(t, rec.Body.Bytes()) != "upstream_refresh_unavailable" || st.Disabled || calls.Load() != 1 {
			t.Fatalf("disabled=%v calls=%d status=%d", st.Disabled, calls.Load(), rec.Code)
		}
	}
}
