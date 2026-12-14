// p2_disabled_and_login_test.go 钉住 plan:qa-r1-sched-panel 的 P2-1 / P2-2 / P1-1：
//   - overview / packages 排除 Disabled 账号（保留 Paused、单号仍可见余额），
//     且 packages 不再对禁用号打上游 CreditPackages，并返回 excluded_disabled；
//   - 解冻/禁用/移除/导入都会失效积分构成缓存（5 分钟 TTL 不再展示旧集合）；
//   - 导入时「今天已签到」按幂等成功记 NoteCheckin，初始余额走 ResourceDetail（含到期明细）；
//   - CN 登录链路注入确定性设备三头，global 域不带。
package panel

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

// pkgResourceBody 计费 get-user-resource 响应：remain=640 / size=1000，且带周期到期时间（
// 供 ResourceDetail 解析 earliest_expire 与临期额度）。
func pkgResourceBody() string {
	end := time.Now().Add(30 * time.Hour).Format("2006-01-02 15:04:05")
	return `{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CycleCapacitySize":1000,"CycleCapacityRemain":640,"CycleCapacityUsed":360,"CycleEndTime":"` + end + `"}]}}}}`
}

// newStatsPanel 构造一个最小面板（APIKey 便于走 mux 的真实鉴权路径）。
func newStatsPanel(up *upstream.Client, accounts ...*auth.Auth) (*Panel, *pool.Pool) {
	p := pool.New("")
	for _, a := range accounts {
		p.Add(a)
	}
	return New(Config{Version: "test", APIKey: "k", Pool: p, Upstream: up, AuthDir: ""}), p
}

// panelReq 直接调用 handler（绕过 mux 的鉴权）。
func panelReq(t *testing.T, h http.HandlerFunc, method, target string, body *bytes.Buffer, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body != nil {
		req = httptest.NewRequest(method, target, body)
	} else {
		req = httptest.NewRequest(method, target, nil)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

// decodeJSON 把响应体解成 map，便于按字段断言。
func decodeJSON(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("响应非 JSON: %v (body=%q)", err, rec.Body.String())
	}
	return m
}

// TestOverviewExcludesDisabledAccounts overview 的积分总量/额度合计/临期提醒排除禁用号，
// 但单号记录仍全量返回（禁用号卡片照常显示余额），并给出 excluded_disabled 计数。
func TestOverviewExcludesDisabledAccounts(t *testing.T) {
	up := &upstream.Client{}
	p, poolRef := newStatsPanel(up,
		&auth.Auth{UID: "live", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999},
		&auth.Auth{UID: "off", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999},
		&auth.Auth{UID: "pause", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999},
	)
	now := time.Now()
	poolRef.SetCredits("live", 100, 200)
	poolRef.SetCredits("off", 1000, 2000)
	poolRef.SetCredits("pause", 10, 20)
	poolRef.UpdateResourceDetail("live", 100, now.Add(30*24*time.Hour), 50, 70)
	poolRef.UpdateResourceDetail("off", 1000, now.Add(30*24*time.Hour), 900, 900)
	poolRef.UpdateResourceDetail("pause", 10, now.Add(30*24*time.Hour), 5, 7)
	poolRef.Disable("off", "manual disable (panel)")
	if !poolRef.Pause("pause") {
		t.Fatal("Pause(pause) 应成功")
	}

	rec := panelReq(t, p.overview, http.MethodGet, "/panel/api/overview", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("overview status=%d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeJSON(t, rec)

	// live(100) + pause(10)，off(1000) 被排除。
	if got := m["total_credits"].(float64); got != 110 {
		t.Errorf("total_credits=%v want 110（禁用号不参与聚合）", got)
	}
	if got := m["total_credits_cap"].(float64); got != 220 {
		t.Errorf("total_credits_cap=%v want 220（pause 照常计入）", got)
	}
	if got := m["urgent_48h_credits"].(float64); got != 55 {
		t.Errorf("urgent_48h_credits=%v want 55（live 50 + pause 5）", got)
	}
	if got := m["urgent_72h_credits"].(float64); got != 77 {
		t.Errorf("urgent_72h_credits=%v want 77（live 70 + pause 7）", got)
	}
	if got := m["excluded_disabled"].(float64); got != 1 {
		t.Errorf("excluded_disabled=%v want 1", got)
	}
	accs, _ := m["accounts"].([]any)
	if len(accs) != 3 {
		t.Fatalf("accounts 必须全量返回（禁用号卡片照常可见余额）: %d", len(accs))
	}
	var offCredits float64
	for _, it := range accs {
		row := it.(map[string]any)
		if row["uid"] == "off" {
			offCredits, _ = row["credits"].(float64)
		}
	}
	if offCredits != 1000 {
		t.Errorf("禁用号单号余额应保持可见: credits=%v want 1000", offCredits)
	}
}

// TestPackagesSkipsDisabledAccounts packages 不打禁用号的上游计费端点（省一轮上游调用），
// 保留 paused（积分仍有效），并在响应里返回 excluded_disabled。
func TestPackagesSkipsDisabledAccounts(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(pkgResourceBody()))
	}))
	defer srv.Close()

	up := &upstream.Client{HTTP: srv.Client(), BillingBaseCN: srv.URL}
	p, poolRef := newStatsPanel(up,
		&auth.Auth{UID: "live", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999},
		&auth.Auth{UID: "off", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999},
		&auth.Auth{UID: "pause", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999},
	)
	poolRef.Disable("off", "manual disable (panel)")
	poolRef.Pause("pause")

	rec := panelReq(t, p.packages, http.MethodGet, "/panel/api/packages?refresh=1", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("packages status=%d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeJSON(t, rec)
	rows, _ := m["accounts"].([]any)
	if len(rows) != 2 {
		t.Fatalf("只应查询可用账号（live/pause）: rows=%d want 2", len(rows))
	}
	if got := m["excluded_disabled"].(float64); got != 1 {
		t.Errorf("excluded_disabled=%v want 1", got)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("上游 CreditPackages 调用次数=%d want 2（禁用号不得打上游）", got)
	}
	for _, it := range rows {
		if it.(map[string]any)["uid"] == "off" {
			t.Error("已禁用账号不应出现在积分构成里")
		}
	}

	// 缓存载荷同样带 excluded_disabled（stale 返回路径也要能展示"已排除 N 个"）。
	cached, ok := p.stalePackages()
	if !ok {
		t.Fatal("全部账号都取到数据时应写入缓存")
	}
	if got, _ := cached["excluded_disabled"].(int); got != 1 {
		t.Errorf("缓存 excluded_disabled=%v want 1", cached["excluded_disabled"])
	}
}

// TestPackagesCacheInvalidatedByAccountOps 解冻/禁用/移除（以及导入）都必须显式失效
// 积分构成缓存，否则 5 分钟 TTL 内页面仍展示旧账号集合。
func TestPackagesCacheInvalidatedByAccountOps(t *testing.T) {
	up := &upstream.Client{}
	cases := []struct {
		name   string
		uid    string
		call   func(p *Panel, poolRef *pool.Pool, t *testing.T)
		verify func(poolRef *pool.Pool, uid string)
	}{
		{
			name: "revive",
			uid:  "u1",
			call: func(p *Panel, poolRef *pool.Pool, t *testing.T) {
				poolRef.Disable("u1", "manual disable (panel)")
				rec := panelReq(t, func(w http.ResponseWriter, r *http.Request) {
					r.SetPathValue("uid", "u1")
					p.accountRevive(w, r)
				}, http.MethodPost, "/panel/api/accounts/u1/revive", nil, "")
				if rec.Code != http.StatusOK {
					t.Fatalf("revive status=%d body=%s", rec.Code, rec.Body.String())
				}
			},
			verify: func(poolRef *pool.Pool, uid string) {
				if st, _ := poolRef.Status(uid); st.Disabled {
					t.Errorf("revive 后不应仍被禁用: %+v", st)
				}
			},
		},
		{
			name: "disable",
			uid:  "u1",
			call: func(p *Panel, poolRef *pool.Pool, t *testing.T) {
				rec := panelReq(t, func(w http.ResponseWriter, r *http.Request) {
					r.SetPathValue("uid", "u1")
					p.accountDisable(w, r)
				}, http.MethodPost, "/panel/api/accounts/u1/disable", nil, "")
				if rec.Code != http.StatusOK {
					t.Fatalf("disable status=%d body=%s", rec.Code, rec.Body.String())
				}
			},
			verify: func(poolRef *pool.Pool, uid string) {
				if st, _ := poolRef.Status(uid); !st.Disabled {
					t.Errorf("disable 后应被禁用: %+v", st)
				}
			},
		},
		{
			name: "remove",
			uid:  "u1",
			call: func(p *Panel, poolRef *pool.Pool, t *testing.T) {
				rec := panelReq(t, func(w http.ResponseWriter, r *http.Request) {
					r.SetPathValue("uid", "u1")
					p.accountRemove(w, r)
				}, http.MethodPost, "/panel/api/accounts/u1/remove", nil, "")
				if rec.Code != http.StatusOK {
					t.Fatalf("remove status=%d body=%s", rec.Code, rec.Body.String())
				}
			},
			verify: func(poolRef *pool.Pool, uid string) {
				if _, ok := poolRef.Status(uid); ok {
					t.Errorf("remove 后账号应已出池")
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, poolRef := newStatsPanel(up, &auth.Auth{UID: c.uid, AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
			p.storePackages(map[string]any{"accounts": []any{}, "cached": true}, time.Now())
			if _, ok := p.cachedPackages(time.Now()); !ok {
				t.Fatal("前置：缓存应已写入")
			}
			c.call(p, poolRef, t)
			if _, ok := p.cachedPackages(time.Now()); ok {
				t.Errorf("%s 后积分构成缓存必须失效（否则 TTL 内展示旧集合）", c.name)
			}
			c.verify(poolRef, c.uid)
		})
	}
}

// TestImportAlreadyCheckinAndResourceDetail 导入时：
//   - 上游「今天已签到」按幂等成功记 NoteCheckin(already)，不算失败；
//   - 初始余额/到期明细走 ResourceDetail（credits + earliest_expire 一次到位）；
//   - 导入后立即失效积分构成缓存。
func TestImportAlreadyCheckinAndResourceDetail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/daily-checkin"):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":10001,"msg":"今天已签到"}`))
		case strings.HasSuffix(r.URL.Path, "/get-user-resource"):
			_, _ = w.Write([]byte(pkgResourceBody()))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	up := &upstream.Client{HTTP: srv.Client(), BillingBaseCN: srv.URL}
	p, poolRef := newStatsPanel(up)
	p.cfg.AuthDir = t.TempDir()
	p.storePackages(map[string]any{"accounts": []any{}, "cached": true}, time.Now())

	payload, _ := json.Marshal([]cockpitAccount{{
		UID:          "imported",
		Nickname:     "导入号",
		AccessToken:  "at",
		RefreshToken: "rt",
		ExpiresAt:    time.Now().Add(72 * time.Hour).Unix(),
		Domain:       "copilot.tencent.com",
	}})
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "accounts.json")
	if err != nil {
		t.Fatalf("multipart: %v", err)
	}
	_, _ = fw.Write(payload)
	_ = mw.Close()

	rec := panelReq(t, p.importCockpit, http.MethodPost, "/panel/api/import/cockpit", &body, mw.FormDataContentType())
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeJSON(t, rec)
	if got := m["imported"].(float64); got != 1 {
		t.Fatalf("imported=%v want 1 (body=%s)", got, rec.Body.String())
	}
	// 已签到属幂等成功：不得进错误列表。
	if errs, _ := m["errors"].([]any); len(errs) != 0 {
		t.Errorf("「今天已签到」不应记为导入错误: %v", errs)
	}

	st, ok := poolRef.Status("imported")
	if !ok {
		t.Fatal("导入后账号应已入池")
	}
	if st.LastCheckinStatus != "already" {
		t.Errorf("last_checkin_status=%q want already（幂等已签也要记）", st.LastCheckinStatus)
	}
	if st.LastCheckinAt.IsZero() {
		t.Error("last_checkin_at 未写入")
	}
	if st.Credits != 640 {
		t.Errorf("初始余额 credits=%v want 640（ResourceDetail）", st.Credits)
	}
	if st.CreditsTotal != 1000 {
		t.Errorf("初始总额 credits_total=%v want 1000", st.CreditsTotal)
	}
	if st.EarliestExpire.IsZero() {
		t.Error("初始 earliest_expire 应来自 ResourceDetail（面板到期提醒不必等首轮刷新）")
	}
	if _, ok := p.cachedPackages(time.Now()); ok {
		t.Error("导入成功后积分构成缓存必须失效")
	}
}

// TestLoginDeviceHeadersCNOnly CN 登录链路注入确定性设备三头；global 域保持零回归。
func TestLoginDeviceHeadersCNOnly(t *testing.T) {
	uuidV4 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

	cn := httptest.NewRequest(http.MethodPost, "https://copilot.tencent.com/v2/plugin/auth/state?platform=CLI", nil)
	commonHeaders(cn, originRefererCN)
	dev := cn.Header.Get("X-Device-Id")
	if dev == "" {
		t.Fatal("CN auth/state 必须带 X-Device-Id")
	}
	if !uuidV4.MatchString(dev) {
		t.Errorf("X-Device-Id=%q 不是小写 UUID v4", dev)
	}
	if got := cn.Header.Get("X-Channel-Device-Id"); got != dev {
		t.Errorf("X-Channel-Device-Id=%q want 与 X-Device-Id 同值 %q", got, dev)
	}
	if got := cn.Header.Get("X-Device-Name"); got != "MacBook%20Pro" {
		t.Errorf("X-Device-Name=%q want MacBook%%20Pro", got)
	}
	// 确定性：同一主机每次派生一致（官方桌面端同机同 id）。
	cn2 := httptest.NewRequest(http.MethodPost, "https://copilot.tencent.com/v2/plugin/auth/state?platform=CLI", nil)
	commonHeaders(cn2, originRefererCN)
	if got := cn2.Header.Get("X-Device-Id"); got != dev {
		t.Errorf("设备头必须确定（%q != %q）", got, dev)
	}

	// global 域官方 web 链路不带这三个头。
	gl := httptest.NewRequest(http.MethodPost, "https://www.workbuddy.ai/v2/plugin/auth/state?platform=CLI", nil)
	commonHeaders(gl, originRefererGlobal)
	for _, h := range []string{"X-Device-Id", "X-Channel-Device-Id", "X-Device-Name"} {
		if got := gl.Header.Get(h); got != "" {
			t.Errorf("global 域不得注入 %s（got %q）", h, got)
		}
	}
}
