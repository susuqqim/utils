// p0_auth_replay_test.go QA 回归：
//   - P0-1 refreshToken 一次性轮换：写出一条新请求后绝不重放旧 RT；建连前失败才允许重试 1 次；
//     单飞内先 BackfillRealm + SaveAtomic 再广播结果；写盘失败保留内存新 token；
//     RefreshTokenIfNeeded 并发单飞（锁内二次确认）不重复轮换；
//   - P0-2 / P2-3 IsSessionRevoked、sanitizeErrBody、env.Code!=0 且 msg 为空时的摘要提取；
//   - P1-3 14024 模型池限额归 ErrSoftRate；11166 / is offline since 归 ErrModelBlocked 且透出替代模型；
//   - P1-1 版本常量、X-Agent-Core 仅 CN、X-Stainless-Package-Version、配置覆盖优先级。
package upstream

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

type replayTestRT func(*http.Request) (*http.Response, error)

func (f replayTestRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func markRequestWritten(r *http.Request) {
	if tr := httptrace.ContextClientTrace(r.Context()); tr != nil && tr.WroteRequest != nil {
		tr.WroteRequest(httptrace.WroteRequestInfo{})
	}
}

func replayJSONResp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// TestRefreshNoReplayAfterWroteRequest 一旦 httptrace.WroteRequest 触发，
// 任何超时 / 连接重置 / HTTP 408/502/503 / 响应截断都绝不能重放旧 refreshToken。
func TestRefreshNoReplayAfterWroteRequest(t *testing.T) {
	t.Run("transport_errors_after_write", func(t *testing.T) {
		cases := []struct {
			name string
			err  error
		}{
			{"net_op_error_connection_reset", &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}},
			{"unexpected_eof", io.ErrUnexpectedEOF},
			{"plain_eof", io.EOF},
			{"deadline_exceeded", contextDeadlineErr{}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				c := &Client{
					ChatBaseCN: "https://chat.example",
					HTTP: &http.Client{Transport: replayTestRT(func(r *http.Request) (*http.Response, error) {
						calls.Add(1)
						markRequestWritten(r)
						return nil, tc.err
					})},
				}
				a := &auth.Auth{UID: "u-replay-" + tc.name, AccessToken: "at-old", RefreshToken: "rt-old", ExpiresAt: 1}
				if err := c.RefreshToken(a); err == nil {
					t.Fatal("写出后传输错误应返回 error")
				}
				if got := calls.Load(); got != 1 {
					t.Fatalf("写出后严禁重放：/token/refresh 调用次数=%d want 1", got)
				}
				if a.AccessTokenValue() != "at-old" || a.RefreshTokenValue() != "rt-old" {
					t.Fatalf("失败时不得改写 token: at=%q rt=%q", a.AccessTokenValue(), a.RefreshTokenValue())
				}
			})
		}
	})

	t.Run("http_error_and_truncated_no_retry", func(t *testing.T) {
		cases := []struct {
			name   string
			status int
			body   string
		}{
			{"http_408", http.StatusRequestTimeout, `{"code":408,"msg":"timeout"}`},
			{"http_502", http.StatusBadGateway, `bad gateway`},
			{"http_503", http.StatusServiceUnavailable, `unavailable`},
			{"truncated_json", http.StatusOK, `{"code":0,"data":{"accessToken":"at-new"`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				c := &Client{
					ChatBaseCN: "https://chat.example",
					HTTP: &http.Client{Transport: replayTestRT(func(r *http.Request) (*http.Response, error) {
						calls.Add(1)
						markRequestWritten(r)
						return replayJSONResp(tc.status, tc.body), nil
					})},
				}
				a := &auth.Auth{UID: "u-http-" + tc.name, AccessToken: "at-old", RefreshToken: "rt-old", ExpiresAt: 1}
				if err := c.RefreshToken(a); err == nil {
					t.Fatalf("%s 应返回 error", tc.name)
				}
				if got := calls.Load(); got != 1 {
					t.Fatalf("%s 收到响应/截断后严禁重放：调用次数=%d want 1", tc.name, got)
				}
			})
		}
	})
}

// contextDeadlineErr 模拟 net.Error Timeout（与 context.DeadlineExceeded 同类）。
type contextDeadlineErr struct{}

func (contextDeadlineErr) Error() string   { return "context deadline exceeded" }
func (contextDeadlineErr) Timeout() bool   { return true }
func (contextDeadlineErr) Temporary() bool { return true }

// TestRefreshRetriesOnceBeforeWrite 未写出（建连失败）时允许安全重试 1 次。
func TestRefreshRetriesOnceBeforeWrite(t *testing.T) {
	var calls atomic.Int32
	c := &Client{
		ChatBaseCN: "https://chat.example",
		HTTP: &http.Client{Transport: replayTestRT(func(r *http.Request) (*http.Response, error) {
			n := calls.Add(1)
			if n == 1 {
				// 未调用 WroteRequest：模拟 dial 建连失败。
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
			}
			return replayJSONResp(http.StatusOK,
				`{"code":0,"data":{"accessToken":"at-new","refreshToken":"rt-new","expiresIn":3600}}`), nil
		})},
	}
	a := &auth.Auth{UID: "u-prewrite", AccessToken: "at-old", RefreshToken: "rt-old", ExpiresAt: 1}
	if err := c.RefreshToken(a); err != nil {
		t.Fatalf("建连前失败应重试成功，实得 %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("建连前失败应恰好重试 1 次：调用次数=%d want 2", got)
	}
	if a.AccessTokenValue() != "at-new" || a.RefreshTokenValue() != "rt-new" {
		t.Fatalf("token 未更新: at=%q rt=%q", a.AccessTokenValue(), a.RefreshTokenValue())
	}
}

// TestRefreshSingleFlightPersistsBeforeBroadcast 单飞内 BackfillRealm + SaveAtomic
// 先于 close(done)：并发等待者返回时磁盘文件已是新 token。
func TestRefreshSingleFlightPersistsBeforeBroadcast(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workbuddy_save.json")
	var calls atomic.Int32
	c := &Client{
		ChatBaseCN: "https://chat.example",
		HTTP: &http.Client{Transport: replayTestRT(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			time.Sleep(60 * time.Millisecond)
			return replayJSONResp(http.StatusOK,
				`{"code":0,"data":{"accessToken":"at-new","refreshToken":"rt-new","expiresIn":3600}}`), nil
		})},
	}
	a := &auth.Auth{UID: "u-save", AccessToken: "at-old", RefreshToken: "rt-old", ExpiresAt: 1, FilePath: path}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = c.RefreshToken(a)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("并发 refresh #%d err=%v", i, err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("单飞失效：refresh 调用次数=%d want 1", got)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("等待者返回时 auth 文件应已落盘: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("落盘 JSON 损坏: %v\n%s", err, raw)
	}
	adoc, _ := doc["auth"].(map[string]any)
	if adoc == nil || adoc["accessToken"] != "at-new" || adoc["refreshToken"] != "rt-new" {
		t.Fatalf("落盘 token 不是新值: %s", raw)
	}
	if a.RealmStored() != "cn" {
		t.Fatalf("BackfillRealm 应补 realm=cn，实得 %q", a.RealmStored())
	}
}

// TestRefreshSaveFailureKeepsMemoryToken SaveAtomic 失败仅记 WARN：刷新仍算成功，
// 内存中的新 token 保留可用。
func TestRefreshSaveFailureKeepsMemoryToken(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Client{
		ChatBaseCN: "https://chat.example",
		HTTP: &http.Client{Transport: replayTestRT(func(r *http.Request) (*http.Response, error) {
			return replayJSONResp(http.StatusOK,
				`{"code":0,"data":{"accessToken":"at-new","refreshToken":"rt-new","expiresIn":3600}}`), nil
		})},
	}
	a := &auth.Auth{
		UID: "u-savefail", AccessToken: "at-old", RefreshToken: "rt-old", ExpiresAt: 1,
		FilePath: filepath.Join(blocker, "workbuddy.json"),
	}
	if err := c.RefreshToken(a); err != nil {
		t.Fatalf("写盘失败不得把刷新判失败，实得 %v", err)
	}
	if a.AccessTokenValue() != "at-new" || a.RefreshTokenValue() != "rt-new" {
		t.Fatalf("写盘失败后内存新 token 丢失: at=%q rt=%q", a.AccessTokenValue(), a.RefreshTokenValue())
	}
}

// TestRefreshTokenIfNeededConcurrentSingleFlight 并发 RefreshTokenIfNeeded 共用单飞，
// 只真正刷新一次；第一次刷新后 token 已远期，后续/第二波调用直接快速返回。
func TestRefreshTokenIfNeededConcurrentSingleFlight(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(100 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"accessToken":"at-new","refreshToken":"rt-new","expiresIn":3600}}`))
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL}
	a := &auth.Auth{
		UID: "u-ifneeded", AccessToken: "at-old", RefreshToken: "rt-old",
		ExpiresAt: time.Now().Add(5 * time.Minute).Unix(), // skew 10m 内
	}

	const n = 8
	start := make(chan struct{})
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = c.RefreshTokenIfNeeded(a, 10*time.Minute)
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("并发 RefreshTokenIfNeeded #%d err=%v", i, err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("并发单飞失效：/token/refresh 调用次数=%d want 1", got)
	}
	if a.AccessTokenValue() != "at-new" || a.RefreshTokenValue() != "rt-new" {
		t.Fatalf("token 未更新: at=%q rt=%q", a.AccessTokenValue(), a.RefreshTokenValue())
	}
	// 已刷到远期：再次调用不得重复轮换 RT。
	if err := c.RefreshTokenIfNeeded(a, 10*time.Minute); err != nil {
		t.Fatalf("二次 RefreshTokenIfNeeded err=%v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("token 已在有效期后仍触发 refresh：调用次数=%d want 1", got)
	}
}

func TestIsSessionRevoked(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"challenge_session_revoked", &Error{Challenge: `Bearer realm="copilot", error="invalid_token", error_description="Session has been revoked"`}, true},
		{"msg_refresh_token_revoked", &Error{Msg: `code=12153 msg=refresh token revoked`}, true},
		{"msg_token_has_been_revoked", &Error{Msg: `token has been revoked`}, true},
		{"wrapped", fmt.Errorf("wrap: %w", &Error{Msg: `refresh token revoked`}), true},
		{"invalid_only", &Error{Challenge: `Bearer error="invalid_token"`, Msg: `invalid token`}, false},
		{"plain_error", errors.New("session has been revoked"), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsSessionRevoked(tc.err); got != tc.want {
				t.Fatalf("IsSessionRevoked=%v want %v", got, tc.want)
			}
		})
	}
}

func TestSanitizeErrBodyRedactsAndStripsHTML(t *testing.T) {
	raw := `<html><head><style>.login{color:red}</style>` +
		`<script>var a="Bearer sk-live-secret123456"; var b="eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abcdef123456";</script>` +
		`</head><body>401 Authorization Required</body></html>`
	out := sanitizeErrBody(raw, 500)
	for _, forbidden := range []string{"sk-live-secret123456", "eyJhbGciOiJIUzI1NiJ9", "color:red", "var a="} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("sanitizeErrBody 未脱敏/剥离 %q: %q", forbidden, out)
		}
	}
	if !strings.Contains(out, "401 Authorization Required") {
		t.Fatalf("可见错误摘要丢失: %q", out)
	}
	// 直接 Bearer/JWT 脱敏
	red := sanitizeErrBody("upstream said Bearer abcdef123456 and token eyJhbGciOiJIUzI1NiJ9.payloadpart", 300)
	if strings.Contains(red, "abcdef123456") || strings.Contains(red, "eyJhbGciOiJIUzI1NiJ9") {
		t.Fatalf("Bearer/JWT 未脱敏: %q", red)
	}
	if !strings.Contains(red, "***REDACTED***") {
		t.Fatalf("未出现脱敏占位: %q", red)
	}
}

func TestParseJSONResponseSanitizesHTTPError(t *testing.T) {
	body := `<html><head><script>var k="Bearer sk-live-secret999";</script></head><body>Authorization Required</body></html>`
	resp := &http.Response{
		StatusCode: http.StatusUnauthorized,
		Header: http.Header{
			"Content-Type":     []string{"text/html"},
			"Www-Authenticate": []string{`Bearer realm="copilot", error="invalid_token"`},
		},
		Body: io.NopCloser(strings.NewReader(body)),
	}
	_, _, err := parseJSONResponse(resp)
	var ue *Error
	if !errors.As(err, &ue) || ue.Kind != ErrAuthInvalid {
		t.Fatalf("期望 ErrAuthInvalid，实得 %v", err)
	}
	if strings.Contains(ue.Msg, "sk-live-secret999") || strings.Contains(ue.Msg, "<script") {
		t.Fatalf("错误正文未脱敏: %q", ue.Msg)
	}
	if !strings.Contains(ue.Msg, "Authorization Required") {
		t.Fatalf("错误摘要丢失: %q", ue.Msg)
	}
	if !strings.Contains(ue.Challenge, "invalid_token") {
		t.Fatalf("Challenge 丢失: %q", ue.Challenge)
	}
}

func TestParseJSONResponseEmptyMsgExtractsSummary(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantSub string
	}{
		{"top_level_message", `{"code":1234,"message":"structured failure detail"}`, "structured failure detail"},
		{"nested_error_message", `{"code":1234,"error":{"message":"nested failure detail"}}`, "nested failure detail"},
		{"raw_body_fallback", `{"code":1234,"detail":"raw detail only"}`, "raw detail only"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}
			_, _, err := parseJSONResponse(resp)
			var ue *Error
			if !errors.As(err, &ue) {
				t.Fatalf("期望 *Error，实得 %v", err)
			}
			if !strings.Contains(ue.Msg, "code=1234") {
				t.Fatalf("Msg 缺业务 code: %q", ue.Msg)
			}
			if !strings.Contains(ue.Msg, tc.wantSub) {
				t.Fatalf("env.Msg 空时摘要未提取 %q: %q", tc.wantSub, ue.Msg)
			}
		})
	}
}

func Test14024ModelPoolLimitClassification(t *testing.T) {
	bodies := []string{
		`{"code":14024,"msg":"UsageLimitExceededModelPool"}`,
		`{"code": 14024, "msg":"pool limited"}`,
		`{"code":"14024"}`,
		`{"error":{"message":"UsageLimitExceededModelPool"}}`,
	}
	for _, body := range bodies {
		if !IsModelPoolLimit(body) {
			t.Errorf("IsModelPoolLimit(%q)=false want true", body)
		}
		if !IsModelRateLimit(body) {
			t.Errorf("IsModelRateLimit(%q)=false want true", body)
		}
		for _, status := range []int{429, 400, 403, 500, 503} {
			if got := ClassifyResp(status, body, ""); got != ErrSoftRate {
				t.Errorf("ClassifyResp(%d, %q)=%v want ErrSoftRate", status, body, got)
			}
		}
	}
	if IsModelPoolLimit(`{"code":6004,"msg":"model rate limit"}`) {
		t.Error("6004 不应被误判为 14024")
	}
}

// TestModelLimitCodeNumericBoundary 业务码必须**整段等值**：`"code":140240` /
// `"code":60040` 只是前缀包含 14024 / 6004，不得被判成模型级限流（否则无关错误
// 会错误地放走账号冷却、或从无关 429 文案解析出重置时间）。
func TestModelLimitCodeNumericBoundary(t *testing.T) {
	notPool := []string{
		`{"code":140240,"msg":"unrelated business code"}`,
		`{"code":1402400}`,
		`{"code":"140240"}`,
		`{"code":"140240","msg":"x"}`,
		`{"error":{"code":140240}}`,
		`"code":140240`, // 非完整 JSON 碎片同样不能前缀命中
	}
	for _, body := range notPool {
		if IsModelPoolLimit(body) {
			t.Errorf("IsModelPoolLimit(%q)=true want false（14024 只是前缀）", body)
		}
		if IsModelRateLimit(body) {
			t.Errorf("IsModelRateLimit(%q)=true want false（14024 只是前缀）", body)
		}
	}
	notRate := []string{
		`{"code":60040,"msg":"unrelated business code"}`,
		`{"code":600400}`,
		`{"code":"60040"}`,
		`{"error":{"code":60040}}`,
		`"code":60040`, // 非完整 JSON 碎片同样不能前缀命中
	}
	for _, body := range notRate {
		if IsModelRateLimit(body) {
			t.Errorf("IsModelRateLimit(%q)=true want false（6004 只是前缀）", body)
		}
	}
	// 正例仍须命中：数字/字符串、带不带尾随标点都要成立（尾边界不能误伤）。
	for _, body := range []string{
		`{"code":6004}`,
		`{"code":6004,"msg":"将在 2026-09-11 18:33:27 UTC+8 重置"}`,
		`{"code":"6004"}`,
		`{"code": 6004 }`,
	} {
		if !IsModelRateLimit(body) {
			t.Errorf("IsModelRateLimit(%q)=false want true", body)
		}
	}
	for _, body := range []string{
		`{"code":14024}`,
		`{"code":14024,"msg":"UsageLimitExceededModelPool"}`,
		`{"code":"14024"}`,
		`{"code": 14024 }`,
	} {
		if !IsModelPoolLimit(body) {
			t.Errorf("IsModelPoolLimit(%q)=false want true", body)
		}
	}
}

func Test11166OfflineModelBlockedAndReplacement(t *testing.T) {
	const body = `{"code":11166,"msg":"model [gemini-4-hydrogen] is offline since 2026-12-03 (replacement: gemini-3.5-flash)"}`
	for _, status := range []int{400, 403, 404, 500} {
		if got := ClassifyResp(status, body, ""); got != ErrModelBlocked {
			t.Errorf("ClassifyResp(%d, 11166)=%v want ErrModelBlocked", status, got)
		}
	}
	const textOnly = `model [gemini-4-hydrogen] is offline since 2026-12-03 (replacement: gemini-3.5-flash)`
	if got := ClassifyResp(400, textOnly, ""); got != ErrModelBlocked {
		t.Errorf("is offline since 文案应归 ErrModelBlocked，实得 %v", got)
	}
	if got := ParseOfflineReplacement(body); got != "gemini-3.5-flash" {
		t.Fatalf("ParseOfflineReplacement=%q want gemini-3.5-flash", got)
	}
	if got := ParseOfflineReplacement(`model is offline since 2026-12-03`); got != "" {
		t.Fatalf("无 replacement 时应返回空串，实得 %q", got)
	}
	hint := GatewayHint(ErrModelBlocked, body, HintContext{})
	if !strings.Contains(hint, "gemini-3.5-flash") {
		t.Fatalf("GatewayHint 未透出替代模型: %q", hint)
	}
	plainHint := GatewayHint(ErrModelBlocked, `model not found`, HintContext{})
	if strings.Contains(plainHint, "replacement model") {
		t.Fatalf("普通 ErrModelBlocked 不应出现 replacement 文案: %q", plainHint)
	}
}

func p0HeaderReq(t *testing.T) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "https://chat.example/v2/chat/completions", nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestP1_1VersionsHeadersAndOverridePriority(t *testing.T) {
	prev := auth.GlobalEnabled()
	auth.SetGlobalEnabled(true)
	t.Cleanup(func() { auth.SetGlobalEnabled(prev) })

	if defaultClientVersion != "5.13.2" || defaultClientVersionGlobal != "5.12.5" ||
		defaultCliVersion != "2.185.0" || defaultCliVersionGlobal != "2.181.0" ||
		defaultStainlessPackageVersion != "7.39.0" {
		t.Fatalf("版本常量 = CN %q/%q global %q/%q stainless %q",
			defaultClientVersion, defaultCliVersion, defaultClientVersionGlobal,
			defaultCliVersionGlobal, defaultStainlessPackageVersion)
	}
	if desktopUA != "WorkBuddy/5.13.2 WorkBuddy/5.13.2 CLI/2.185.0" {
		t.Errorf("desktopUA=%q want CN 5.13.2/2.185.0", desktopUA)
	}

	cn := &auth.Auth{UID: "p0-cn", AccessToken: "at"}
	global := &auth.Auth{UID: "p0-g", AccessToken: "at", Domain: "www.workbuddy.ai"}

	// CN：UA/X-IDE-Version 5.13.2 + CLI 2.185.0，X-Agent-Core + X-Stainless 都发。
	reqCN := p0HeaderReq(t)
	(&Client{GlobalEnabled: true}).ChatHeaders(reqCN, cn, "", ChatMeta{})
	if got, want := reqCN.Header.Get("User-Agent"), "WorkBuddy/5.13.2 WorkBuddy/5.13.2 CLI/2.185.0"; got != want {
		t.Errorf("CN UA=%q want %q", got, want)
	}
	if got := reqCN.Header.Get("X-IDE-Version"); got != "5.13.2" {
		t.Errorf("CN X-IDE-Version=%q want 5.13.2", got)
	}
	if got := reqCN.Header.Get("X-Agent-Core"); got != "agent-cli" {
		t.Errorf("CN X-Agent-Core=%q want agent-cli", got)
	}
	if got := reqCN.Header.Get("X-Stainless-Package-Version"); got != "7.39.0" {
		t.Errorf("CN X-Stainless-Package-Version=%q want 7.39.0", got)
	}

	// Global：UA/X-IDE-Version 5.12.5 + CLI 2.181.0；X-Agent-Core 绝不发；X-Stainless 仍发。
	for _, tc := range []struct {
		name string
		c    *Client
	}{
		{"global_enabled_client", &Client{GlobalEnabled: true}},
		{"zero_value_client", &Client{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqG := p0HeaderReq(t)
			tc.c.ChatHeaders(reqG, global, "", ChatMeta{})
			if got, want := reqG.Header.Get("User-Agent"), "WorkBuddy/5.12.5 WorkBuddy AI/5.12.5 CLI/2.181.0"; got != want {
				t.Errorf("Global UA=%q want %q", got, want)
			}
			if got := reqG.Header.Get("X-IDE-Version"); got != "5.12.5" {
				t.Errorf("Global X-IDE-Version=%q want 5.12.5", got)
			}
			if got := reqG.Header.Get("X-Agent-Core"); got != "" {
				t.Errorf("Global 不得发 X-Agent-Core（仅 CN 发），实得 %q", got)
			}
			if got := reqG.Header.Get("X-Stainless-Package-Version"); got != "7.39.0" {
				t.Errorf("Global X-Stainless-Package-Version=%q want 7.39.0", got)
			}
		})
	}

	// 配置覆盖优先级：client_version / cli_version 覆盖两域；user_agent 覆盖整条 UA。
	for _, a := range []*auth.Auth{cn, global} {
		req := p0HeaderReq(t)
		(&Client{ClientVersion: "9.9.9", CliVersion: "9.8.7", GlobalEnabled: true}).ChatHeaders(req, a, "", ChatMeta{})
		platform := "WorkBuddy"
		if a.IsGlobal() {
			platform = "WorkBuddy AI"
		}
		wantUA := "WorkBuddy/9.9.9 " + platform + "/9.9.9 CLI/9.8.7"
		if got := req.Header.Get("User-Agent"); got != wantUA {
			t.Errorf("[%s] 版本覆盖 UA=%q want %q", a.UID, got, wantUA)
		}
		if got := req.Header.Get("X-IDE-Version"); got != "9.9.9" {
			t.Errorf("[%s] 版本覆盖 X-IDE-Version=%q want 9.9.9", a.UID, got)
		}
	}
	reqUA := p0HeaderReq(t)
	(&Client{UserAgent: "Custom/1.0", ClientVersion: "9.9.9", CliVersion: "9.8.7"}).ChatHeaders(reqUA, cn, "", ChatMeta{})
	if got := reqUA.Header.Get("User-Agent"); got != "Custom/1.0" {
		t.Errorf("user_agent 覆盖优先级最高，实得 %q", got)
	}
}
