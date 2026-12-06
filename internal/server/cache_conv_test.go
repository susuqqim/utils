package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/upstream"
)

// resolveCacheConvID 三级优先级（移植上游 20254d8）：body → 头 → **会话 key**（回退是关键）。
func TestResolveCacheConvID(t *testing.T) {
	h := func(v string) http.Header {
		hh := http.Header{}
		if v != "" {
			hh.Set("X-Conversation-ID", v)
		}
		return hh
	}
	cases := []struct{ name, body, header, sess, want string }{
		{"body 优先", `{"conversation_id":"cb"}`, "ch", "s1", "cb"},
		{"body 空用头", `{}`, "ch", "s1", "ch"},
		{"两源皆空 ⇒ 回退会话 key", `{}`, "", "s1", "s1"},
		{"头纯空白视作空", `{}`, "   ", "s1", "s1"},
		{"全空 ⇒ 空（由注入器定值兜底）", `{}`, "", "", ""},
	}
	for _, c := range cases {
		if got := resolveCacheConvID([]byte(c.body), h(c.header), c.sess); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

func TestStableConvID(t *testing.T) {
	if got := stableConvID(""); got != "" {
		t.Fatalf("empty stickyKey should return empty, got %q", got)
	}
	a1 := stableConvID("fp:deadbeef01234567")
	a2 := stableConvID("fp:deadbeef01234567")
	b := stableConvID("fp:01234567deadbeef")
	if len(a1) != 32 {
		t.Fatalf("stableConvID len=%d want 32 (%q)", len(a1), a1)
	}
	if a1 != a2 {
		t.Errorf("same stickyKey must produce identical convID: %q vs %q", a1, a2)
	}
	if a1 == b {
		t.Errorf("distinct stickyKeys must produce distinct convIDs: %q", a1)
	}
}

// TestChatFingerprintStableConversationID 回归测试：无 conversation_id / X-Conversation-ID 的
// 标准 OpenAI 多轮请求（ZCode / DSH 形态）必须基于首条 user 消息指纹发送跨轮恒定的 32 hex
// X-Conversation-ID，不同对话则自动隔离，避免上游多副本 KV-Cache 路由漂移。
func TestChatFingerprintStableConversationID(t *testing.T) {
	var convIDs []string
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			convIDs = append(convIDs, r.Header.Get("X-Conversation-ID"))
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sseOK)),
			}, nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u-cache", AccessToken: "tok", RefreshToken: "rt", ExpiresAt: 9999999999}),
		Upstream: up,
	})

	// 同一对话第 1 轮与第 2 轮（首条 user 消息相同，无显式 conversation_id）
	turn1 := `{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"system","content":"sys"},{"role":"user","content":"帮我排查缓存命中率"}]}`
	turn2 := `{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"system","content":"sys"},{"role":"user","content":"帮我排查缓存命中率"},{"role":"assistant","content":"好的"},{"role":"user","content":"继续看日志"}]}`
	// 新对话（首条 user 消息不同）
	other := `{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"system","content":"sys"},{"role":"user","content":"写一个排序函数"}]}`

	for _, body := range []string{turn1, turn2, other} {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
		}
	}
	if len(convIDs) != 3 {
		t.Fatalf("got %d outbound calls want 3", len(convIDs))
	}
	for i, id := range convIDs {
		if len(id) != 32 {
			t.Errorf("call %d X-Conversation-ID=%q len=%d want 32 hex", i+1, id, len(id))
		}
	}
	if convIDs[0] != convIDs[1] {
		t.Errorf("same conversation turns should share X-Conversation-ID: turn1=%q turn2=%q", convIDs[0], convIDs[1])
	}
	if convIDs[0] == convIDs[2] {
		t.Errorf("different conversations should have distinct X-Conversation-ID: %q", convIDs[0])
	}
}
