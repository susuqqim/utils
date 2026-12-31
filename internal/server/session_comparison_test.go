package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/upstream"
)

// No real account or network. Compare the conversation IDs seen by a mock upstream.
func TestLocalConversationComparison(t *testing.T) {
	var ids []string
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			ids = append(ids, r.Header.Get("X-Conversation-ID"))
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sseOK))}, nil
		})},
		ChatBaseCN: "https://fake.example", BillingBaseCN: "https://fake.example",
	}
	h := NewHandler(Config{Pool: testPoolWith(&auth.Auth{UID: "mock", AccessToken: "mock", RefreshToken: "mock", ExpiresAt: 9999999999}), Upstream: up})
	send := func(sid, first, tail string, count int) string {
		t.Helper()
		tools := make([]any, count)
		for i := range tools {
			tools[i] = map[string]any{"type": "function", "function": map[string]any{"name": fmt.Sprintf("read_%d", i), "parameters": map[string]string{"type": "object"}}}
		}
		b, err := json.Marshal(map[string]any{"model": "cn:deepseek-v4.1-flash", "stream": true, "tools": tools, "messages": []map[string]string{{"role": "user", "content": first}, {"role": "assistant", "content": "ok"}, {"role": "user", "content": tail}}})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(string(b)))
		if sid != "" {
			r.Header.Set("X-Session-ID", sid)
		}
		rec := httptest.NewRecorder()
		n := len(ids)
		h.ServeHTTP(rec, r)
		if rec.Code != 200 || len(ids) != n+1 || ids[n] == "" {
			t.Fatalf("status %d, outbound requests %d", rec.Code, len(ids)-n)
		}
		return ids[n]
	}
	a := send("alpha", "first", "one", 32)
	if a != send("alpha", "changed", "two", 134) {
		t.Error("explicit session changed")
	}
	if a == send("beta", "first", "one", 32) {
		t.Error("distinct explicit sessions shared an ID")
	}
	b := send("", "first", "one", 56)
	if b != send("", "first", "two", 137) {
		t.Error("fallback no longer groups identical first messages")
	}
	if b == send("", "changed", "one", 56) {
		t.Error("different first messages shared an ID")
	}
}
