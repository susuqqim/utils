// p0_auth_and_jitter_test.go 钉住 plan:qa-r1-sched-panel 的 P0-2 / P0-3 语义：
//   - 保活 12153 → 用 AT 探活实证：可用→renew_dead、吊销/失效→立即禁用、
//     瞬时/非实证错误→保守降级为不可续期（绝不误杀）；
//   - 余额 401 → 刷新；刷新失败时 revoked 立即禁用、非 revoked 12153 走连续计数；
//   - 签到 / 连登（streak-bonus）/ 旅行 401 → 单次自愈重试，刷新失败反馈给池；
//   - keepaliveRenewBefore 窗口跳过未临期号，force=true 全量刷新；
//   - taskSlotJitter / taskAccountDelay / taskAccountJitter 零值不 sleep、热更新并发安全。
package scheduler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

// p0FarExpiry 远期 AT 到期（Unix 秒）：保证 upstream.SessionDeadButUsable() 为 true。
const p0FarExpiry = int64(9999999999)

// p0Stub 按「路径后缀」路由的测试上游桩，并按后缀计数调用次数。
// 每个 handler 收到的是该后缀上的第 n 次调用（1-based），便于"第一次 401、第二次成功"。
type p0Stub struct {
	mu       sync.Mutex
	routes   []p0Route
	counters map[string]*atomic.Int32
}

type p0Route struct {
	suffix string
	fn     func(n int32, w http.ResponseWriter, r *http.Request)
}

func newP0Stub() *p0Stub {
	return &p0Stub{counters: map[string]*atomic.Int32{}}
}

// on 注册一个后缀路由；同一请求可能命中多个后缀时按**注册顺序**优先。
func (s *p0Stub) on(suffix string, fn func(n int32, w http.ResponseWriter, r *http.Request)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routes = append(s.routes, p0Route{suffix: suffix, fn: fn})
}

// count 已发生的调用次数（未注册路由返回 0）。
func (s *p0Stub) count(suffix string) int32 {
	s.mu.Lock()
	c := s.counters[suffix]
	s.mu.Unlock()
	if c == nil {
		return 0
	}
	return c.Load()
}

func (s *p0Stub) counterLocked(suffix string) *atomic.Int32 {
	if c, ok := s.counters[suffix]; ok {
		return c
	}
	c := &atomic.Int32{}
	s.counters[suffix] = c
	return c
}

func (s *p0Stub) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		var hit *p0Route
		for i := range s.routes {
			if strings.HasSuffix(r.URL.Path, s.routes[i].suffix) {
				hit = &s.routes[i]
				break
			}
		}
		var n int32
		if hit != nil {
			n = s.counterLocked(hit.suffix).Add(1)
		}
		s.mu.Unlock()
		if hit == nil {
			http.NotFound(w, r)
			return
		}
		hit.fn(n, w, r)
	}))
}

// p0WriteAuthInvalid 模拟网关点名 invalid_token 的 401（ErrAuthInvalid，可刷新重试）。
func p0WriteAuthInvalid(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="copilot", error="invalid_token"`)
	w.Header().Set("Content-Type", "text/html")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`<html><body>401 Authorization Required</body></html>`))
}

// p0WriteSessionDead 模拟 12153「Offline user session not found」（ErrSessionDead）。
func p0WriteSessionDead(w http.ResponseWriter) {
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"code":12153,"msg":"Offline user session not found"}`))
}

// p0WriteRevoked 模拟 RT 被一次性轮换吊销（IsSessionRevoked 命中 msg 关键词）。
func p0WriteRevoked(w http.ResponseWriter) {
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write([]byte(`{"code":400,"msg":"refresh token revoked"}`))
}

// p0WriteRefreshOK 模拟刷新成功。
func p0WriteRefreshOK(w http.ResponseWriter) {
	_, _ = w.Write([]byte(`{"code":0,"data":{"accessToken":"at-new","refreshToken":"rt-new","expiresIn":3600}}`))
}

const p0ResourceBody = `{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CycleCapacitySize":1000,"CycleCapacityRemain":640,"CycleCapacityUsed":360}]}}}}`

func p0Client(srv *httptest.Server) *upstream.Client {
	return &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
}

func p0Account(uid string, expiresAt int64) *auth.Auth {
	return &auth.Auth{UID: uid, AccessToken: "at", RefreshToken: "rt", ExpiresAt: expiresAt}
}

// TestKeepaliveProbeATAliveMarksRenewDead 12153 + AT 探活成功 ⇒ 只标不可续期：
// 不累计 session dead、不禁用（AT 实测仍能打计费端点，说明对话还能用）。
func TestKeepaliveProbeATAliveMarksRenewDead(t *testing.T) {
	stub := newP0Stub()
	stub.on("/token/refresh", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteSessionDead(w) })
	stub.on("/get-user-resource", func(n int32, w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(p0ResourceBody))
	})
	srv := stub.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(p0Account("u1", p0FarExpiry))
	s := New(Config{Pool: p, Upstream: p0Client(srv)})
	s.RunKeepaliveNow()

	st, _ := p.Status("u1")
	if st.Disabled {
		t.Fatalf("AT 探活成功的号不得被 12153 误杀: %+v", st)
	}
	if !st.RenewDead {
		t.Fatalf("AT 实测可用时应标记不可续期（renew_dead）: %+v", st)
	}
	if got := p.SessionDeadFails("u1"); got != 0 {
		t.Fatalf("SessionDeadFails=%d want 0（不得累计未实证的 12153）", got)
	}
	if got := stub.count("/get-user-resource"); got != 1 {
		t.Fatalf("AT 探活调用次数=%d want 1", got)
	}
	if got := stub.count("/token/refresh"); got != 1 {
		t.Fatalf("refresh 调用次数=%d want 1", got)
	}
}

// TestKeepaliveProbeATRevokedDisables 12153 + AT 探活实证 401 ⇒ 立即禁用（需重新登录），
// 不再拿「本地 expires_at 未过期」当免死金牌。
func TestKeepaliveProbeATRevokedDisables(t *testing.T) {
	stub := newP0Stub()
	stub.on("/token/refresh", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteSessionDead(w) })
	stub.on("/get-user-resource", func(n int32, w http.ResponseWriter, _ *http.Request) {
		p0WriteAuthInvalid(w)
	})
	srv := stub.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(p0Account("u1", p0FarExpiry))
	s := New(Config{Pool: p, Upstream: p0Client(srv)})
	s.RunKeepaliveNow()

	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Fatalf("AT 探活实证 401 应立即禁用: %+v", st)
	}
	if st.DisabledReason != "session revoked (re-login required)" {
		t.Fatalf("disabled_reason=%q want session revoked (re-login required)", st.DisabledReason)
	}
	if st.RenewDead {
		t.Fatalf("已禁用的号不应再标 renew_dead（应走禁用终态）: %+v", st)
	}
}

// TestKeepaliveProbeTransientKeepsAccount 12153 + 探活遇非实证错误（404/网络/5xx 同分支）
// ⇒ 保守降级为不可续期：不杀号、不累计 12153。
//
// 这里用 404 而非 500：5xx 会命中 billing 的「瞬时错误有界重试」（内部 2s+4s 退避），
// 单测耗时会被放大，而两者走的是同一个保守分支（非 AuthInvalid / 非 SessionDead）。
func TestKeepaliveProbeTransientKeepsAccount(t *testing.T) {
	stub := newP0Stub()
	stub.on("/token/refresh", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteSessionDead(w) })
	stub.on("/get-user-resource", func(n int32, w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "gateway hiccup", http.StatusNotFound)
	})
	srv := stub.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(p0Account("u1", p0FarExpiry))
	s := New(Config{Pool: p, Upstream: p0Client(srv)})
	s.RunKeepaliveNow()

	st, _ := p.Status("u1")
	if st.Disabled {
		t.Fatalf("探活遇瞬时/非实证错误不得杀号: %+v", st)
	}
	if !st.RenewDead {
		t.Fatalf("探活无定论时应保守降级为不可续期: %+v", st)
	}
	if got := p.SessionDeadFails("u1"); got != 0 {
		t.Fatalf("SessionDeadFails=%d want 0", got)
	}
}

// TestKeepaliveRenewWindowSkipsFarExpiry keepaliveRenewBefore 窗口内的号才刷新；
// force=true 时忽略窗口全量刷新。
func TestKeepaliveRenewWindowSkipsFarExpiry(t *testing.T) {
	stub := newP0Stub()
	stub.on("/token/refresh", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteRefreshOK(w) })
	srv := stub.server()
	defer srv.Close()

	p := pool.New("")
	now := time.Now().Unix()
	p.Add(p0Account("far", now+30*24*3600)) // 30 天后过期 → 窗口外，跳过
	p.Add(p0Account("near", now+3600))      // 1 小时后过期 → 窗口内，刷新

	s := New(Config{Pool: p, Upstream: p0Client(srv), KeepaliveRenewBefore: 168 * time.Hour})
	s.RunKeepaliveNow()
	if got := stub.count("/token/refresh"); got != 1 {
		t.Fatalf("定时保活只应刷新临期号：refresh=%d want 1", got)
	}
	if a := p.AuthByUID("far"); a == nil || a.AccessTokenValue() != "at" {
		t.Fatalf("窗口外的远期号不应被刷新: %+v", a)
	}
	if a := p.AuthByUID("near"); a == nil || a.AccessTokenValue() != "at-new" {
		t.Fatalf("窗口内的临期号应被刷新: %+v", a)
	}

	// force=true：运维手动验活，忽略窗口全量刷新。
	s.RunKeepaliveNow(true)
	if got := stub.count("/token/refresh"); got != 3 {
		t.Fatalf("force 应全量刷新：refresh=%d want 3", got)
	}
}

// TestTaskTimingZeroNoSleep 零值抖动/延迟完全不 sleep（否则单测与启动巡检都会白等）。
func TestTaskTimingZeroNoSleep(t *testing.T) {
	s := New(Config{})
	start := time.Now()
	for i := 0; i < 20; i++ {
		s.sleepAccountGap()
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("零值配置下 sleepAccountGap 不应 sleep（20 次耗时 %v）", d)
	}
	if d := randomDuration(0); d != 0 {
		t.Fatalf("randomDuration(0)=%v want 0", d)
	}
	if d := randomDuration(-time.Second); d != 0 {
		t.Fatalf("randomDuration(负数)=%v want 0", d)
	}
	for i := 0; i < 200; i++ {
		if d := randomDuration(5 * time.Millisecond); d < 0 || d > 5*time.Millisecond {
			t.Fatalf("randomDuration 越界: %v", d)
		}
	}
}

// TestSetTaskTimingConcurrentSafe SetTaskTiming 与各读取方并发时不得出现数据竞态
// （go test -race 门禁），且负值被钳到 0。
func TestSetTaskTimingConcurrentSafe(t *testing.T) {
	s := New(Config{})
	var wg sync.WaitGroup
	stop := make(chan struct{})

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			s.SetTaskTiming(time.Duration(i)*time.Second, 5*time.Millisecond, time.Millisecond, time.Millisecond)
		}
		close(stop)
	}()
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = s.keepaliveRenewBefore()
				_ = s.taskSlotJitter()
				_ = randomDuration(2 * time.Millisecond)
			}
		}()
	}
	wg.Wait()

	// 负值钳 0：避免热更新把「负数窗口」写进排程（那会让条件恒真/恒假，语义不明）。
	s.SetTaskTiming(-time.Hour, -time.Second, -time.Second, -time.Second)
	if got := s.keepaliveRenewBefore(); got != 0 {
		t.Fatalf("负数 renewBefore 应钳为 0，got %v", got)
	}
	if got := s.taskSlotJitter(); got != 0 {
		t.Fatalf("负数 slotJitter 应钳为 0，got %v", got)
	}
}

// TestCheckin401SelfHealRetriesOnce 签到 401（invalid_token）→ 刷新 → 重试一次成功。
func TestCheckin401SelfHealRetriesOnce(t *testing.T) {
	stub := newP0Stub()
	stub.on("/token/refresh", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteRefreshOK(w) })
	stub.on("/daily-checkin", func(n int32, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			p0WriteAuthInvalid(w)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{}}`))
	})
	stub.on("/get-user-resource", func(n int32, w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(p0ResourceBody))
	})
	srv := stub.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(p0Account("u1", p0FarExpiry))
	s := New(Config{Pool: p, Upstream: p0Client(srv)})

	out, err := s.CheckinAll()
	if err != nil {
		t.Fatalf("CheckinAll: %v", err)
	}
	if len(out) != 1 || out[0].Status != CheckinOK {
		t.Fatalf("签到应自愈成功: %+v", out)
	}
	if got := stub.count("/daily-checkin"); got != 2 {
		t.Fatalf("签到调用次数=%d want 2（401 后重试一次）", got)
	}
	if got := stub.count("/token/refresh"); got != 1 {
		t.Fatalf("refresh 次数=%d want 1", got)
	}
	if st, _ := p.Status("u1"); st.Disabled {
		t.Fatalf("自愈成功的号不得禁用: %+v", st)
	}
}

// TestCheckin401RefreshRevokedDisables 签到 401 且刷新实证吊销 ⇒ 立即禁用并反馈到池。
func TestCheckin401RefreshRevokedDisables(t *testing.T) {
	stub := newP0Stub()
	stub.on("/token/refresh", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteRevoked(w) })
	stub.on("/daily-checkin", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteAuthInvalid(w) })
	stub.on("/get-user-resource", func(n int32, w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(p0ResourceBody))
	})
	srv := stub.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(p0Account("u1", p0FarExpiry))
	s := New(Config{Pool: p, Upstream: p0Client(srv)})

	out, err := s.CheckinAll()
	if err != nil {
		t.Fatalf("CheckinAll: %v", err)
	}
	if len(out) != 1 || out[0].Status != CheckinFail {
		t.Fatalf("吊销会话的签到应记失败: %+v", out)
	}
	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Fatalf("会话被吊销应立即禁用: %+v", st)
	}
	if st.DisabledReason != "session revoked (re-login required)" {
		t.Fatalf("disabled_reason=%q", st.DisabledReason)
	}
	if got := stub.count("/daily-checkin"); got != 1 {
		t.Fatalf("吊销后不应再重试签到：calls=%d want 1", got)
	}
}

// TestCheckin401RefreshSessionDeadSkipsResource 签到 401 + 刷新返回 12153（刷新失败）
// ⇒ 同一轮不再打 UserResource，session dead 只记 1 次（第十一轮审计 P2 回归）。
func TestCheckin401RefreshSessionDeadSkipsResource(t *testing.T) {
	stub := newP0Stub()
	stub.on("/token/refresh", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteSessionDead(w) })
	stub.on("/daily-checkin", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteAuthInvalid(w) })
	// UserResource 即使被调用也返回 401：老逻辑会因此再刷一次、把 session dead 记成 2 次。
	stub.on("/get-user-resource", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteAuthInvalid(w) })
	srv := stub.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(p0Account("u1", p0FarExpiry))
	s := New(Config{Pool: p, Upstream: p0Client(srv)})

	out, err := s.CheckinAll()
	if err != nil {
		t.Fatalf("CheckinAll: %v", err)
	}
	if len(out) != 1 || out[0].Status != CheckinFail {
		t.Fatalf("刷新失败的签到应记 fail: %+v", out)
	}
	if got := stub.count("/get-user-resource"); got != 0 {
		t.Fatalf("401 自愈失败后同一轮不得再查 user-resource：calls=%d want 0", got)
	}
	if got := stub.count("/daily-checkin"); got != 1 {
		t.Fatalf("刷新失败不得重试签到：calls=%d want 1", got)
	}
	if got := stub.count("/token/refresh"); got != 1 {
		t.Fatalf("refresh 次数=%d want 1", got)
	}
	if got := p.SessionDeadFails("u1"); got != 1 {
		t.Fatalf("SessionDeadFails=%d want 1（同一轮不得重复计数）", got)
	}
}

// TestStreakBonus401SelfHealRetriesOnce 连登状态 401 → 刷新 → 重试一次成功。
func TestStreakBonus401SelfHealRetriesOnce(t *testing.T) {
	stub := newP0Stub()
	stub.on("/token/refresh", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteRefreshOK(w) })
	stub.on("/activity/growth/heatmap", func(n int32, w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{"cells":[]}}`))
	})
	stub.on("/billing/meter/claim-gift", func(n int32, w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
	})
	stub.on("/billing/meter/claim-compensation", func(n int32, w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
	})
	stub.on("/activity/growth/streak", func(n int32, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			p0WriteAuthInvalid(w)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"redemption_status":{"tier_7d_status":"claimed","tier_14d_status":"locked","tier_28d_status":"locked"}}}`))
	})
	stub.on("/activity/growth/lottery/summary", func(n int32, w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{"chances":0}}`))
	})
	srv := stub.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(p0Account("u1", p0FarExpiry))
	s := New(Config{Pool: p, Upstream: p0Client(srv)})
	s.RunStreakBonusNow()

	if got := stub.count("/activity/growth/streak"); got != 2 {
		t.Fatalf("连登状态调用次数=%d want 2（401 后重试一次）", got)
	}
	if got := stub.count("/token/refresh"); got != 1 {
		t.Fatalf("refresh 次数=%d want 1", got)
	}
	if got := stub.count("/activity/growth/lottery/summary"); got != 1 {
		t.Fatalf("自愈后应继续走完抽奖查询：calls=%d want 1", got)
	}
	if st, _ := p.Status("u1"); st.Disabled {
		t.Fatalf("自愈成功的号不得禁用: %+v", st)
	}
}

// TestStreakBonus401RefreshRevokedDisables 连登 401 且刷新实证吊销 ⇒ 禁用并中止本轮。
func TestStreakBonus401RefreshRevokedDisables(t *testing.T) {
	stub := newP0Stub()
	stub.on("/token/refresh", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteRevoked(w) })
	stub.on("/activity/growth/heatmap", func(n int32, w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{"cells":[]}}`))
	})
	stub.on("/billing/meter/claim-gift", func(n int32, w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
	})
	stub.on("/billing/meter/claim-compensation", func(n int32, w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
	})
	stub.on("/activity/growth/streak", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteAuthInvalid(w) })
	stub.on("/activity/growth/lottery/summary", func(n int32, w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{"chances":0}}`))
	})
	srv := stub.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(p0Account("u1", p0FarExpiry))
	s := New(Config{Pool: p, Upstream: p0Client(srv)})
	s.RunStreakBonusNow()

	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Fatalf("会话被吊销应立即禁用: %+v", st)
	}
	if got := stub.count("/activity/growth/streak"); got != 1 {
		t.Fatalf("吊销后不得再重试连登状态：calls=%d want 1", got)
	}
	if got := stub.count("/activity/growth/lottery/summary"); got != 0 {
		t.Fatalf("吊销后应中止本轮（不再查抽奖次数）：calls=%d want 0", got)
	}
}

// TestTravel401SelfHealRetriesOnce 旅行 buddy/info 401 → 刷新 → 重试一次成功。
func TestTravel401SelfHealRetriesOnce(t *testing.T) {
	stub := newP0Stub()
	stub.on("/token/refresh", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteRefreshOK(w) })
	stub.on("/activity/growth/buddy/info", func(n int32, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			p0WriteAuthInvalid(w)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"buddy":{"id":1,"name":"档案喵"}}}`))
	})
	stub.on("/activity/growth/buddy/travel/status", func(n int32, w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{"state":"idle"}}`))
	})
	stub.on("/activity/growth/buddy/travel/depart", func(n int32, w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
	})
	srv := stub.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(p0Account("u1", p0FarExpiry))
	s := New(Config{Pool: p, Upstream: p0Client(srv)})
	s.RunTravelNow()

	if got := stub.count("/activity/growth/buddy/info"); got != 2 {
		t.Fatalf("buddy/info 调用次数=%d want 2（401 后重试一次）", got)
	}
	if got := stub.count("/activity/growth/buddy/travel/depart"); got != 1 {
		t.Fatalf("自愈后应继续推进状态机：depart=%d want 1", got)
	}
	if got := stub.count("/token/refresh"); got != 1 {
		t.Fatalf("refresh 次数=%d want 1", got)
	}
}

// TestTravel401RefreshRevokedDisables 旅行 401 且刷新实证吊销 ⇒ 禁用并中止该号本轮。
func TestTravel401RefreshRevokedDisables(t *testing.T) {
	stub := newP0Stub()
	stub.on("/token/refresh", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteRevoked(w) })
	stub.on("/activity/growth/buddy/info", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteAuthInvalid(w) })
	srv := stub.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(p0Account("u1", p0FarExpiry))
	s := New(Config{Pool: p, Upstream: p0Client(srv)})
	s.RunTravelNow()

	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Fatalf("会话被吊销应立即禁用: %+v", st)
	}
	if got := stub.count("/activity/growth/buddy/info"); got != 1 {
		t.Fatalf("吊销后不得再重试：calls=%d want 1", got)
	}
}

// TestBalance401RefreshRevokedDisables 余额 401 → 刷新实证吊销 ⇒ 立即禁用（不再豁免）。
func TestBalance401RefreshRevokedDisables(t *testing.T) {
	stub := newP0Stub()
	stub.on("/token/refresh", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteRevoked(w) })
	stub.on("/get-user-resource", func(n int32, w http.ResponseWriter, _ *http.Request) { p0WriteAuthInvalid(w) })
	srv := stub.server()
	defer srv.Close()

	p := pool.New("")
	p.Add(p0Account("u1", p0FarExpiry))
	s := New(Config{Pool: p, Upstream: p0Client(srv)})
	s.RunBalanceRefreshNow()

	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Fatalf("余额 401 + 刷新实证吊销应立即禁用: %+v", st)
	}
	if st.DisabledReason != "session revoked (re-login required)" {
		t.Fatalf("disabled_reason=%q", st.DisabledReason)
	}
}
