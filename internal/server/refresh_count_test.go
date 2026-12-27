package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

// Observation only. All traffic stays inside the fake transport. No credentials or files are loaded.
func TestRefreshCountSharedFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		chatCode bool
		n        int
		parallel bool
	}{
		{"single", false, 1, false},
		{"cached", false, 3, false},
		{"burst", false, 3, true},
		{"directCode", true, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var chat, refresh atomic.Int32
			ready := make(chan struct{})
			up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
				if strings.Contains(r.URL.Path, "token/refresh") {
					refresh.Add(1)
					return 401, `{"code":12153,"msg":"unclassified"}`, nil
				}
				if chat.Add(1) == int32(tc.n) {
					close(ready)
				}
				if tc.parallel {
					select {
					case <-ready:
					case <-time.After(2 * time.Second):
						t.Error("requests did not overlap")
					}
				}
				if tc.chatCode {
					return 401, `{"code":12153,"msg":"unclassified"}`, nil
				}
				return 401, gwHTML401, http.Header{"Www-Authenticate": []string{`Bearer realm="copilot", error="invalid_token"`}}
			})
			p := testPoolWith(&auth.Auth{UID: "sim", AccessToken: "dummy-a", RefreshToken: "dummy-r", ExpiresAt: time.Now().Add(2 * time.Hour).Unix()})
			h := NewHandler(Config{Pool: p, Upstream: up})
			done := make(chan int, tc.n)
			send := func(i int) {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":"glm-5.2","messages":[{"role":"user","content":"synthetic-%d"}]}`, i))))
				done <- w.Code
			}
			for i := 0; i < tc.n; i++ {
				if tc.parallel {
					go send(i)
				} else {
					send(i)
				}
			}
			for i := 0; i < tc.n; i++ {
				<-done
			}
			st, _ := p.Status("sim")
			t.Logf("case=%s chat=%d refresh=%d remaining_counter=%d disabled=%t", tc.name, chat.Load(), refresh.Load(), p.SessionDeadFails("sim"), st.Disabled)
			if !tc.chatCode && (st.Disabled || p.SessionDeadFails("sim") != 1) {
				t.Fatal("one actual failed refresh must count once")
			}
			if tc.chatCode && (!st.Disabled || refresh.Load() != 0) {
				t.Fatal("direct 12153 policy inadvertently changed")
			}
			activity := p.AuthByUID("sim").RefreshActivity()
			if !tc.chatCode && (activity.Attempts != 1 || activity.Joined+activity.Cached != uint64(tc.n-1) || activity.Failed != 1) {
				t.Fatalf("refresh observation mismatch: %+v", activity)
			}
			if int(chat.Load()) != tc.n {
				t.Errorf("want %d chats", tc.n)
			}
			if !tc.chatCode && refresh.Load() != 1 {
				t.Error("expected a single mock refresh")
			}
		})
	}
}

// Independent results with the same error text still count separately.
func TestRefreshCountIndependentResults(t *testing.T) {
	a := &auth.Auth{UID: "sim", AccessToken: "dummy-a", RefreshToken: "dummy-r", ExpiresAt: time.Now().Add(2 * time.Hour).Unix()}
	p := testPoolWith(a)
	for i := 1; i <= 3; i++ {
		up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
			if strings.Contains(r.URL.Path, "token/refresh") {
				return 401, sessionDead401Body, nil
			}
			return 401, gwHTML401, http.Header{"Www-Authenticate": []string{"Bearer error=\"invalid_token\""}}
		})
		h := NewHandler(Config{Pool: p, Upstream: up})
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"synthetic"}]}`))
		h.ServeHTTP(httptest.NewRecorder(), req)
		st, _ := p.Status("sim")
		if st.Disabled != (i == 3) {
			t.Fatalf("step %d disabled=%t", i, st.Disabled)
		}
		if i < 3 && p.SessionDeadFails("sim") != i {
			t.Fatalf("step %d failed", i)
		}
	}
}

func TestRefreshCountLoginGuard(t *testing.T) {
	a := &auth.Auth{UID: "sim", AccessToken: "new"}
	p := testPoolWith(a)
	old := &auth.Auth{UID: "sim", AccessToken: "new"}
	p.NoteSessionDeadIfCurrent(old, "new")
	p.NoteSessionDeadIfCurrent(a, "old")
	if p.SessionDeadFails("sim") != 0 {
		t.Fatal("stale login charged")
	}
	p.NoteSessionDeadIfCurrent(a, "new")
	if p.SessionDeadFails("sim") != 1 {
		t.Fatal("current login not counted")
	}
}

func TestRefreshCountDelayed401(t *testing.T) {
	a := &auth.Auth{UID: "sim", AccessToken: "current", RefreshToken: "dummy"}
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		t.Error("delayed 401 rotated credentials again")
		return 401, sessionDead401Body, nil
	})
	if err := up.RefreshAfter401For(a, "previous"); err != nil {
		t.Fatal(err)
	}
}
