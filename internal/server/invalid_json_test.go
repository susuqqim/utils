package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/upstream"
)

// 【回归，2026-11-28】入站非 JSON 必须在本地 400 拒收：不打上游、不进轮转、不扣积分。
//
// 修复前：非 JSON 体只在 json.Unmarshal 失败时回 400 invalid_json，且不剥离 UTF-8 BOM
// （带 BOM 的**合法** JSON 也会被判非法）。上游对畸形体的回执是 11101
// （Unmarshal chat params failed），一旦漏到上游就是白烧一次账号调用。
//
// 断言三件事：HTTP 400 且 error.code=invalid_request、错误文案回显开头片段且为合法 UTF-8、
// 上游收到 **0** 次请求（fake upstream 的计数器即"是否进过轮转"）。
func TestNonJSONBodyRejectedLocally(t *testing.T) {
	cases := []struct {
		name         string
		body         string
		wantFragment string // 文案里应回显的开头片段（""=空体，只断言不崩）
	}{
		{"原始HTTP报文", "POST /v2/chat HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n", "POST /v2/chat"},
		{"截断JSON", `{"model":"x"`, "model"},
		{"空体", "", ""},
		{"纯空白", " \r\n\t ", ""},
		{"中文开头的畸形JSON", `你好{"model":"glm-5.3"}`, "你好"},
		// 回显窗口只有 48 字节：长体只能看到开头，故断言开头片段而非尾部的"你好"。
		{"长体截断后的中文尾巴", `{"model":"glm-5.3","messages":[{"role":"user","content":"你好`, "model"},
		{"纯文本中文", "你好，我要一个模型", "你好"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			upstreamCalls := 0
			up := newFakeUpstream(t, func(authz string) (int, string, bool) {
				upstreamCalls++
				return 200, sseOK, true
			})
			p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999})
			h := NewHandler(Config{Pool: p, Upstream: up})

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(c.body)))

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("应 400 拒收，实得 code=%d body=%s", rec.Code, rec.Body)
			}
			var envelope struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
				t.Fatalf("错误回执不是合法 JSON：%v body=%s", err, rec.Body)
			}
			if envelope.Error.Code != "invalid_request" {
				t.Errorf("error.code=%q want invalid_request（body=%s）", envelope.Error.Code, rec.Body)
			}
			if envelope.Error.Message == "" {
				t.Error("错误文案不得为空（应回显开头片段便于客户端自查）")
			}
			if !utf8.ValidString(envelope.Error.Message) {
				t.Errorf("错误文案不是合法 UTF-8：%q", envelope.Error.Message)
			}
			if strings.ContainsRune(envelope.Error.Message, utf8.RuneError) {
				t.Errorf("错误文案含 U+FFFD（截断劈开了 rune）：%q", envelope.Error.Message)
			}
			if c.wantFragment != "" && !strings.Contains(envelope.Error.Message, c.wantFragment) {
				t.Errorf("文案应包含开头片段 %q，实得 %q", c.wantFragment, envelope.Error.Message)
			}
			if upstreamCalls != 0 {
				t.Errorf("非 JSON 请求不得打到上游（实得 %d 次，说明进了轮转并烧了账号）", upstreamCalls)
			}
		})
	}
}

// 带 UTF-8 BOM 的**合法** JSON 必须正常转发（BOM 在本地剥掉，上游只收裸 JSON）。
// 修复前 BOM 会让 encoding/json 报 invalid character 'ï'，把合法请求误判成非法。
func TestBOMPrefixedJSONForwarded(t *testing.T) {
	var gotBody []byte
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			gotBody, _ = io.ReadAll(r.Body)
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sseOK)),
			}, nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})

	body := "\xef\xbb\xbf" + `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))

	if rec.Code != http.StatusOK {
		t.Fatalf("带 BOM 的合法 JSON 应转发成功，实得 code=%d body=%s", rec.Code, rec.Body)
	}
	if len(gotBody) == 0 {
		t.Fatal("合法请求应转发到上游，实得 0 次")
	}
	if strings.HasPrefix(string(gotBody), "\xef\xbb\xbf") {
		t.Error("出站 body 不应残留 UTF-8 BOM")
	}
	if !json.Valid(gotBody) {
		t.Errorf("出站 body 应是合法 JSON：%q", string(gotBody))
	}
}
