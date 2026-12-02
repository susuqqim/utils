// refresh_401_test.go 钉住「AT 仍有效但 RT 已死」的判定、401 按需刷新的短负缓存，
// 以及并发刷新单飞（同一账号只打一次 /token/refresh，防 RT 轮换竞态）。
package upstream

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

// TestSessionDeadButUsable 只有「AT 非空且按 NeedsRefresh(0) 未过期」才算仍可用。
// 未知/缺省到期时间（exp<=0）必须判不可用：那是"无法证明 AT 还有效"，不能当免死金牌。
func TestSessionDeadButUsable(t *testing.T) {
	future := time.Now().Add(2 * time.Hour).Unix()
	past := time.Now().Add(-time.Minute).Unix()
	at := "at-1"

	cases := []struct {
		name string
		a    *auth.Auth
		want bool
	}{
		{"nil", nil, false},
		{"空 AT", &auth.Auth{ExpiresAt: future}, false},
		{"AT 未过期", &auth.Auth{AccessToken: at, ExpiresAt: future}, true},
		{"AT 已过期", &auth.Auth{AccessToken: at, ExpiresAt: past}, false},
		{"到期时间未知", &auth.Auth{AccessToken: at, ExpiresAt: 0}, false},
		{"刚过期", &auth.Auth{AccessToken: at, ExpiresAt: time.Now().Add(-time.Second).Unix()}, false},
	}
	for _, c := range cases {
		if got := SessionDeadButUsable(c.a); got != c.want {
			t.Errorf("%s: SessionDeadButUsable=%v want %v", c.name, got, c.want)
		}
	}
}

// TestIsRefreshable401 只认 401 且非 session dead（刷新救不回 12153）。
func TestIsRefreshable401(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"invalid_token", &Error{Kind: ErrAuthInvalid, Status: 401}, true},
		{"边缘网关 401", &Error{Kind: ErrGatewayAuth, Status: 401}, true},
		{"包装后的 401", fmt.Errorf("wrap: %w", &Error{Kind: ErrAuthInvalid, Status: 401}), true},
		{"session dead 不可刷", &Error{Kind: ErrSessionDead, Status: 401}, false},
		{"403 不算", &Error{Kind: ErrAuthInvalid, Status: 403}, false},
		{"非 *Error", errors.New("boom"), false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := IsRefreshable401(c.err); got != c.want {
			t.Errorf("%s: IsRefreshable401=%v want %v", c.name, got, c.want)
		}
	}
}

// fakeRefreshServer 可切换行为的 refresh 上游：mode=0 成功，1 → 12153 session dead，
// 2 → 500。calls 统计真正打到 /token/refresh 的次数。
type fakeRefreshServer struct {
	calls atomic.Int32
	mu    sync.Mutex
	mode  int
	delay time.Duration
}

func (f *fakeRefreshServer) setMode(m int) {
	f.mu.Lock()
	f.mode = m
	f.mu.Unlock()
}

func (f *fakeRefreshServer) curMode() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mode
}

func (f *fakeRefreshServer) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		if f.delay > 0 {
			time.Sleep(f.delay)
		}
		switch f.curMode() {
		case 1:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":12153,"msg":"Offline user session not found"}`))
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`oops`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{"accessToken":"at-new","refreshToken":"rt-new","expiresIn":3600}}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newRefreshClient(srv *httptest.Server) *Client {
	return &Client{
		HTTP:       srv.Client(),
		ChatBaseCN: srv.URL,
	}
}

// TestRefreshTokenSingleFlight 两路并发刷新同一账号只打一次上游，且都拿到成功结果。
// 放开单飞后会出现第二次 /token/refresh（拿已被轮换的 RT 再刷 → 401 误杀）。
func TestRefreshTokenSingleFlight(t *testing.T) {
	f := &fakeRefreshServer{delay: 80 * time.Millisecond}
	srv := f.start(t)
	c := newRefreshClient(srv)
	a := &auth.Auth{UID: "u1", AccessToken: "at-old", RefreshToken: "rt-old", ExpiresAt: 1}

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
			t.Fatalf("并发刷新 #%d 失败: %v", i, err)
		}
	}
	if got := f.calls.Load(); got != 1 {
		t.Fatalf("单飞失效：/token/refresh 打了 %d 次，want 1", got)
	}
	if got := a.AccessTokenValue(); got != "at-new" {
		t.Fatalf("AccessToken=%q want at-new", got)
	}
}

// TestRefreshAfter401NegativeCache 失败后同一 RT 在冷却窗口内直接复用错误（不打上游）；
// RT 换了则缓存自动失效；刷新成功后缓存被清空（下次失败仍会真刷）。
func TestRefreshAfter401NegativeCache(t *testing.T) {
	f := &fakeRefreshServer{mode: 1}
	srv := f.start(t)
	c := newRefreshClient(srv)
	a := &auth.Auth{UID: "u1", AccessToken: "at-old", RefreshToken: "rt-1", ExpiresAt: 1}

	// 第 1 次：真打上游，拿到 12153。
	err1 := c.RefreshAfter401(a)
	var ue *Error
	if !errors.As(err1, &ue) || ue.Kind != ErrSessionDead {
		t.Fatalf("首次 401 刷新 err=%v want ErrSessionDead", err1)
	}
	if got := f.calls.Load(); got != 1 {
		t.Fatalf("首次刷新 calls=%d want 1", got)
	}

	// 第 2 次（同 RT）：短负缓存命中，不再打上游。
	err2 := c.RefreshAfter401(a)
	if err2 == nil {
		t.Fatal("冷却窗口内应复用缓存的失败结果")
	}
	if got := f.calls.Load(); got != 1 {
		t.Fatalf("负缓存失效：calls=%d want 1（窗口内不得再打上游）", got)
	}

	// RT 被换过（人工重登/外部刷新）→ 缓存立即失效，重新打上游。
	a.Lock()
	a.RefreshToken = "rt-2"
	a.Unlock()
	_ = c.RefreshAfter401(a)
	if got := f.calls.Load(); got != 2 {
		t.Fatalf("RT 变化后应重新刷新：calls=%d want 2", got)
	}

	// 切成功：先再造一次 RT 变化以绕开上一条失败缓存，再刷新成功。
	a.Lock()
	a.RefreshToken = "rt-3"
	a.Unlock()
	f.setMode(0)
	if err := c.RefreshAfter401(a); err != nil {
		t.Fatalf("成功刷新 err=%v", err)
	}
	if got := a.AccessTokenValue(); got != "at-new" {
		t.Fatalf("AccessToken=%q want at-new", got)
	}

	// 成功后负缓存必须清空：再失败一次（同 RT）应真打上游而不是复用旧错误。
	f.setMode(1)
	before := f.calls.Load()
	_ = c.RefreshAfter401(a)
	if got := f.calls.Load(); got != before+1 {
		t.Fatalf("成功后负缓存未清：calls=%d want %d", got, before+1)
	}
}

// TestRefreshSuccessClears401Cache RefreshToken（保活/临期预刷新）成功后也必须
// 清掉 401 负缓存 —— 否则一次 401 失败会让后续 401 在窗口内继续吃旧错误。
func TestRefreshSuccessClears401Cache(t *testing.T) {
	f := &fakeRefreshServer{mode: 1}
	srv := f.start(t)
	c := newRefreshClient(srv)
	a := &auth.Auth{UID: "u1", AccessToken: "at-old", RefreshToken: "rt-1", ExpiresAt: 1}

	if err := c.RefreshAfter401(a); err == nil {
		t.Fatal("precondition: 首次应失败")
	}
	if got := f.calls.Load(); got != 1 {
		t.Fatalf("precondition calls=%d want 1", got)
	}

	f.setMode(0)
	if err := c.RefreshToken(a); err != nil {
		t.Fatalf("RefreshToken err=%v", err)
	}
	// 成功后 RT 已换新（rt-new）→ 缓存里旧条目即便还在也因 RT 不同而失效；
	// 这里断言的是行为：下一次失败必须真打上游。
	f.setMode(1)
	before := f.calls.Load()
	_ = c.RefreshAfter401(a)
	if got := f.calls.Load(); got != before+1 {
		t.Fatalf("刷新成功后负缓存未清：calls=%d want %d", got, before+1)
	}
}

// TestRefreshAfter401NilAuth nil 账号不得 panic（返回错误即可）。
func TestRefreshAfter401NilAuth(t *testing.T) {
	c := &Client{}
	if err := c.RefreshAfter401(nil); err == nil {
		t.Fatal("nil auth 应返回错误")
	}
	if err := c.RefreshToken(nil); err == nil {
		t.Fatal("RefreshToken(nil) 应返回错误")
	}
}

// TestRefreshKeyUIDPreferred UID 优先、无 UID 回落指针（单飞/负缓存的分组键）。
func TestRefreshKeyUIDPreferred(t *testing.T) {
	a := &auth.Auth{UID: "u1"}
	b := &auth.Auth{UID: "u1"}
	if refreshKey(a) != refreshKey(b) {
		t.Fatal("同 UID 的不同实例必须共享同一单飞键")
	}
	x := &auth.Auth{}
	y := &auth.Auth{}
	if refreshKey(x) == refreshKey(y) {
		t.Fatal("无 UID 时不同实例必须分开（回落指针地址）")
	}
	b1, _ := json.Marshal(refreshKey(x))
	if len(b1) == 0 {
		t.Fatal("refreshKey 不应为空")
	}
}
