// keepalive_401_test.go 钉住批次 2 的三条调度语义：
//   - 手动保活（force）覆盖禁用号，定时排程仍尊重 include_disabled_in_tasks；
//   - RT 已死但 AT 仍有效时标「不可续期」而不累计 12153 误杀健康号；
//   - 聊天侧已实证 401（SessionDeadFails>0）后不再谎报可用，继续累计直至禁用；
//   - 余额刷新遇 401 自动按需刷新并重试一次。
package scheduler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

// TestRunKeepaliveForceCoversDisabled 手动触发覆盖禁用号（运维验活/复活路径），
// 定时排程（force=false）默认跳过禁用号。
func TestRunKeepaliveForceCoversDisabled(t *testing.T) {
	f := &fakeUpstream{}
	srv := f.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Disable("u1", "运维手工禁用")

	s := New(Config{Pool: p, Upstream: &upstream.Client{
		HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL,
	}})

	s.RunKeepaliveNow() // 定时排程：禁用号必须跳过
	if got := f.refreshCalls.Load(); got != 0 {
		t.Fatalf("定时保活不应触碰禁用号：refresh calls=%d want 0", got)
	}

	s.RunKeepaliveNow(true) // 手动触发：覆盖禁用号
	if got := f.refreshCalls.Load(); got != 1 {
		t.Fatalf("手动保活应覆盖禁用号：refresh calls=%d want 1", got)
	}
	// 刷新成功不得顺手复活（禁用是人工决定），只清 session dead 计数。
	if st, _ := p.Status("u1"); !st.Disabled {
		t.Fatalf("刷新成功不应自动复活禁用号: %+v", st)
	}
}

// TestKeepaliveRenewDeadSkipsHealthyAccount RT 返 12153 但 AT 实测仍有效（探活成功）、
// 且聊天侧从未实证 401（SessionDeadFails==0）→ 只标不可续期，不禁用、不累计。
//
// P0-2 起「AT 是否真能用」不再只看本地 expires_at：12153 后会用 UserResource 探活实证。
// 本用例的 mock 必须让探活端点成功（只把 /token/refresh 打成 12153），否则探活 401 会
// 按新规格直接禁用（那属于另一条路径，见 p0_auth_and_jitter_test.go）。
func TestKeepaliveRenewDeadSkipsHealthyAccount(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/get-user-resource") {
			_, _ = w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CycleCapacitySize":1000,"CycleCapacityRemain":640,"CycleCapacityUsed":360}]}}}}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":12153,"msg":"Offline user session not found"}`))
	}))
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	s := New(Config{Pool: p, Upstream: &upstream.Client{
		HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL,
	}})

	for i := 0; i < 3; i++ {
		s.RunKeepaliveNow()
	}
	st, _ := p.Status("u1")
	if st.Disabled {
		t.Fatalf("AT 仍有效的号不得被 12153 误杀: %+v", st)
	}
	if !st.RenewDead {
		t.Fatalf("应标记不可续期（面板需提示重新登录）: %+v", st)
	}
	if got := p.SessionDeadFails("u1"); got != 0 {
		t.Fatalf("SessionDeadFails=%d want 0（不累计未实证的 12153）", got)
	}
}

// TestKeepaliveSessionDeadFailsOverridesUsable 聊天侧已实证 401（SessionDeadFails>0）
// 时，「AT 未过期」不再是免死金牌：继续累计 12153 直至达到阈值禁用。
func TestKeepaliveSessionDeadFailsOverridesUsable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":12153,"msg":"Offline user session not found"}`))
	}))
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.NoteSessionDead("u1") // 聊天侧实证过一次 401 → 计数=1

	s := New(Config{Pool: p, Upstream: &upstream.Client{
		HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL,
	}})

	s.RunKeepaliveNow() // 计数 1 → 2
	if st, _ := p.Status("u1"); st.Disabled {
		t.Fatalf("第 2 次（含实证那次）不应禁用: %+v", st)
	}
	if st, _ := p.Status("u1"); st.RenewDead {
		t.Fatalf("已实证 401 的号不应标不可续期（AT 实际不可用）: %+v", st)
	}
	s.RunKeepaliveNow() // 计数 2 → 3 → 禁用
	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Fatalf("达到阈值应禁用: %+v", st)
	}
	if st.DisabledReason != "12153 session dead" {
		t.Fatalf("disabled_reason=%q want 12153 session dead", st.DisabledReason)
	}
}

// TestBalanceRefreshRefreshesOn401 余额接口 401 → 按需刷新 → 重试一次成功。
// 修复前 401 会被当成普通失败计罚，账号积分永远停在陈旧值。
func TestBalanceRefreshRefreshesOn401(t *testing.T) {
	var meterCalls atomic.Int32
	var refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/token/refresh"):
			refreshCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"data":{"accessToken":"at-new","refreshToken":"rt-new","expiresIn":3600}}`))
		case strings.Contains(r.URL.Path, "get-user-resource"):
			if meterCalls.Add(1) == 1 {
				w.Header().Set("WWW-Authenticate", `Bearer realm="copilot", error="invalid_token"`)
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`<html><body>401 Authorization Required</body></html>`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CycleCapacitySize":1000,"CycleCapacityRemain":640,"CycleCapacityUsed":360}]}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	s := New(Config{Pool: p, Upstream: &upstream.Client{
		HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL,
	}})

	s.RunBalanceRefreshNow()

	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("401 后应刷新一次：refresh calls=%d want 1", got)
	}
	if got := meterCalls.Load(); got != 2 {
		t.Fatalf("刷新后应重试余额接口：meter calls=%d want 2", got)
	}
	st, _ := p.Status("u1")
	if st.Credits != 640 {
		t.Fatalf("重试成功后积分应更新：credits=%v want 640", st.Credits)
	}
	if st.Disabled {
		t.Fatalf("401+刷新成功不得禁用账号: %+v", st)
	}
}

// TestBalanceRefreshSessionDeadCountsInsteadOfExempt 余额接口 401 且刷新返 12153，
// 但 AT 仍未过期、聊天侧也未实证 401。
//
// P0-2 新规格：余额路径**不再**用 SessionDeadButUsable 做「AT 仍可用」豁免
// （余额接口本身已实证 401 ⇒ AT 对该通道不可用），改为走 NoteSessionDead 连续计数：
// 单次不杀号（阈值 3），拿不到定论时既不禁用也不假装可续期。
func TestBalanceRefreshSessionDeadCountsInsteadOfExempt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/token/refresh"):
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":12153,"msg":"Offline user session not found"}`))
		case strings.Contains(r.URL.Path, "get-user-resource"):
			w.Header().Set("WWW-Authenticate", `Bearer realm="copilot", error="invalid_token"`)
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`<html><body>401 Authorization Required</body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	s := New(Config{Pool: p, Upstream: &upstream.Client{
		HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL,
	}})

	s.RunBalanceRefreshNow()

	st, _ := p.Status("u1")
	if st.Disabled {
		t.Fatalf("单次 12153 不得直接禁用（阈值 3）: %+v", st)
	}
	if st.RenewDead {
		t.Fatalf("余额路径已实证 401，不应再标「AT 仍可用/不可续期」: %+v", st)
	}
	if got := p.SessionDeadFails("u1"); got != 1 {
		t.Fatalf("SessionDeadFails=%d want 1（走 NoteSessionDead 连续计数）", got)
	}
}
