// login.go 面板内嵌的 WorkBuddy CN OAuth 设备授权流程（cmd/login 的进程内移植）。
//
//	POST /panel/api/login/start → 拿 state+authUrl，state 存进程内（不再落 /tmp，
//	  原方案在 Windows 上不可用），返回授权 URL；
//	GET  /panel/api/login/poll   → 面板前端每 3s 轮询本接口；未完成返回 done=false，
//	  完成后取 uid/nickname、凭证落盘 auths/workbuddy-<uid>.json、热加载进池
//	  （pool.Add + Revive），并顺带签到 + 余额刷新 —— 免重启加载新账号。
//
// 无 PKCE（workbuddy 设备流由服务端签发 state），请求头与上游端点与 cmd/login 保持一致。
package panel

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

const (
	upstreamBaseCN      = "https://copilot.tencent.com"
	upstreamBaseGlobal  = "https://www.workbuddy.ai"
	originRefererCN     = "https://www.codebuddy.cn"
	originRefererGlobal = "https://www.workbuddy.ai"
	cnCustomChannelID   = "109144"
)

var cnDevFallbackSeq atomic.Uint64

// loginEndpoints 按 realm 返回设备授权三端点（auth/state、token、account）+ Origin。
// realm=="global" → 国际版（workbuddy.ai 同域）；cn/非法/缺省 → CN（零回归）。
func loginEndpoints(realm string) (state, token, account, origin string) {
	if realm == "global" {
		base := upstreamBaseGlobal
		return base + "/v2/plugin/auth/state?platform=CLI",
			base + "/v2/plugin/auth/token?state=",
			base + "/v2/plugin/login/account?state=",
			originRefererGlobal
	}
	base := upstreamBaseCN
	return base + "/v2/plugin/auth/state?platform=CLI",
		base + "/v2/plugin/auth/token?state=",
		base + "/v2/plugin/login/account?state=",
		originRefererCN
}

// loginHTTP 设备授权专用 client：短超时、无 cookie（每请求携带 state，无会话态）。
var loginHTTP = &http.Client{Timeout: 30 * time.Second}

// loginClient 返回面板 OAuth 请求使用的 HTTP client；配置了 LoginTransport 时
// 复用该 Transport（与主站出站代理同出口），否则回落全局 loginHTTP。
func (p *Panel) loginClient() *http.Client {
	if p != nil && p.cfg.LoginTransport != nil {
		return &http.Client{Timeout: 30 * time.Second, Transport: p.cfg.LoginTransport}
	}
	return loginHTTP
}

func loginUAForOrigin(origin string) string {
	if origin == originRefererGlobal {
		return upstream.DefaultLoginUA("global")
	}
	return upstream.DefaultLoginUA("cn")
}

func commonHeaders(req *http.Request, origin string) {
	commonHeadersWithDevice(req, origin, "", "")
}

func commonHeadersWithDevice(req *http.Request, origin, deviceID, deviceName string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Origin", origin)
	req.Header.Set("Referer", origin+"/")
	req.Header.Set("User-Agent", loginUAForOrigin(origin))
	// 国内版桌面端发起授权时会带上设备三头（服务端据此做设备会话归属）。
	// global 域官方 web 链路不带，故只对 CN Origin 补，保持 global 零回归。
	if origin == originRefererCN {
		if deviceID == "" {
			deviceID = newCNDeviceID()
		}
		if deviceName == "" {
			deviceName = cnDeviceNameFor(runtime.GOOS)
		}
		req.Header.Set("X-Device-Id", deviceID)
		req.Header.Set("X-Channel-Device-Id", deviceID)
		req.Header.Set("X-Device-Name", deviceName)
	}
}

// newCNDeviceID 为每次 CN OAuth 会话生成独立的随机小写 RFC 4122 UUID v4。
// 同一授权流的 auth/state → auth/token → login/account 复用同一个，
// 不同账号/不同登录互不撞车（避免多号共享同一主机派生 ID 被服务端强关联）。
func newCNDeviceID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		sum := sha256.Sum256([]byte(fmt.Sprintf("wb2a-dev:%d:%d", time.Now().UnixNano(), cnDevFallbackSeq.Add(1))))
		copy(b[:], sum[:16])
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// cnDeviceNameFor 按宿主平台返回通用 URL 编码设备名（绝不泄漏真实主机名）。
func cnDeviceNameFor(goos string) string {
	switch goos {
	case "windows":
		return "Windows%20PC"
	case "darwin":
		return "MacBook%20Pro"
	default:
		return "Linux%20PC"
	}
}

// validUID 校验上游返回的 uid 是否可安全用于拼文件名。
// 只放行字母、数字、下划线、连字符（腾讯侧 uid 实测为 UUID 形态），
// 长度上限 64 兜底异常超长串；拒绝 . / \ 等路径字符与空串。
func validUID(uid string) bool {
	if uid == "" || len(uid) > 64 {
		return false
	}
	for _, c := range uid {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// apiEnvelope 与 upstream 同形：{code,msg,data}，code!=0 视为业务错误。
type apiEnvelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

// doJSON 发一次 JSON 请求并解信封。origin 为 Origin/Referer 基础域（随 realm 切）。
func doJSON(method, fullURL, bearer string, body io.Reader, origin string) (json.RawMessage, int, error) {
	return doJSONWithClientDevice(loginHTTP, method, fullURL, bearer, body, origin, "", "")
}

func doJSONWithClient(client *http.Client, method, fullURL, bearer string, body io.Reader, origin string) (json.RawMessage, int, error) {
	return doJSONWithClientDevice(client, method, fullURL, bearer, body, origin, "", "")
}

func doJSONWithClientDevice(client *http.Client, method, fullURL, bearer string, body io.Reader, origin, deviceID, deviceName string) (json.RawMessage, int, error) {
	return doJSONWithClientDeviceExtra(client, method, fullURL, bearer, body, origin, deviceID, deviceName, nil)
}

func doJSONWithClientDeviceExtra(client *http.Client, method, fullURL, bearer string, body io.Reader, origin, deviceID, deviceName string, extra map[string]string) (json.RawMessage, int, error) {
	if client == nil {
		client = loginHTTP
	}
	req, err := http.NewRequest(method, fullURL, body)
	if err != nil {
		return nil, 0, err
	}
	commonHeadersWithDevice(req, origin, deviceID, deviceName)
	for k, v := range extra {
		if k != "" && v != "" {
			req.Header.Set(k, v)
		}
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return nil, resp.StatusCode, fmt.Errorf("http_error: upstream %d", resp.StatusCode)
	}
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("parse failed: %w", err)
	}
	if env.Code != 0 {
		return nil, resp.StatusCode, fmt.Errorf("code=%d msg=%s", env.Code, env.Msg)
	}
	return env.Data, resp.StatusCode, nil
}

// loginDeviceTokenFor 读取 OAuth 登录阶段（auth/state、auth/token）可用的 X-Device-Token。
// 优先环境变量，其次复用 upstream.Client 外部来源；未配置时返回空串不注入。
func (p *Panel) loginDeviceTokenFor(realm string) string {
	if v := strings.TrimSpace(os.Getenv("CODEBUDDY_LOGIN_DEVICE_TOKEN")); upstream.ValidDeviceToken(v) {
		return v
	}
	if fp := strings.TrimSpace(os.Getenv("CODEBUDDY_LOGIN_DEVICE_TOKEN_FILE")); fp != "" {
		if b, err := os.ReadFile(fp); err == nil {
			if v := strings.TrimSpace(string(b)); upstream.ValidDeviceToken(v) {
				return v
			}
		}
	}
	if p == nil || p.cfg.Upstream == nil {
		return ""
	}
	return p.cfg.Upstream.LoginDeviceToken(realm)
}

// loginStart 发起设备授权：POST auth/state 拿授权 URL。
// body 可带 {"realm":"global"}（缺省 cn）；state 会话记 realm，poll 同 realm 落盘。
func (p *Panel) loginStart(w http.ResponseWriter, r *http.Request) {
	realm := "cn"
	if r.Body != nil {
		var reqBody struct {
			Realm string `json:"realm"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&reqBody); err == nil {
			if reqBody.Realm == "global" {
				realm = "global"
			}
		}
	}
	epState, _, _, origin := loginEndpoints(realm)
	devID, devName := "", ""
	stateExtra := map[string]string{}
	if realm != "global" {
		devID = newCNDeviceID()
		devName = cnDeviceNameFor(runtime.GOOS)
		stateExtra["X-Custom-Channel-Id"] = cnCustomChannelID
	}
	if dt := p.loginDeviceTokenFor(realm); dt != "" {
		stateExtra["X-Device-Token"] = dt
	}
	data, status, err := doJSONWithClientDeviceExtra(p.loginClient(), http.MethodPost, epState, "", bytes.NewReader([]byte("{}")), origin, devID, devName, stateExtra)
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Sprintf("auth state (upstream %d): %v", status, err))
		return
	}
	var st struct {
		State   string `json:"state"`
		AuthURL string `json:"authUrl"`
	}
	if err := json.Unmarshal(data, &st); err != nil || st.State == "" || st.AuthURL == "" {
		writeErr(w, http.StatusBadGateway, "auth state: missing state or authUrl")
		return
	}
	p.loginMu.Lock()
	// 顺手回收过期会话，防"开弹窗走开"的 state 滞留。
	for s, sess := range p.logins {
		if time.Since(sess.created) > loginTTL {
			delete(p.logins, s)
		}
	}
	p.logins[st.State] = loginSession{created: time.Now(), realm: realm, deviceID: devID, deviceName: devName}
	p.loginMu.Unlock()
	log.Printf("panel: 发起 OAuth 添加账号 realm=%s（state=%s...）", realm, st.State[:min(8, len(st.State))])
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "url": st.AuthURL, "state": st.State, "realm": realm})
}

// loginPoll 轮询登录态。未完成 → {done:false}；完成 → 建凭证、落盘、热加载、签到。
func (p *Panel) loginPoll(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	if state == "" {
		writeErr(w, http.StatusBadRequest, "missing state")
		return
	}
	p.loginMu.Lock()
	sess, known := p.logins[state]
	// TTL 必须在这里也判：回收只在 loginStart 顺手做，若用户不再发起新的添加账号
	// （最常见的情形），过期 state 会一直可用——与 panel.go 的文档口径（TTL 由 poll 剔除）
	// 及错误文案"unknown or expired state"都不一致。
	if known && time.Since(sess.created) > loginTTL {
		delete(p.logins, state)
		known = false
	}
	p.loginMu.Unlock()
	if !known {
		writeErr(w, http.StatusNotFound, "unknown or expired state（请重新发起添加账号）")
		return
	}
	_, epToken, epAcct, origin := loginEndpoints(sess.realm)

	// auth/token 是权威登录状态端点：pending 时业务 code 非 0（"login ing"）。
	// 配置了 X-Device-Token 时在换票阶段一并携带，让签发出的 session 自带设备证明。
	tokExtra := map[string]string{}
	if dt := p.loginDeviceTokenFor(sess.realm); dt != "" {
		tokExtra["X-Device-Token"] = dt
	}
	tokRaw, _, err := doJSONWithClientDeviceExtra(p.loginClient(), http.MethodGet, epToken+state, "", nil, origin, sess.deviceID, sess.deviceName, tokExtra)
	if err != nil {
		// pending / 未完成：面板前端继续轮询。
		writeJSON(w, http.StatusOK, map[string]any{"done": false, "message": err.Error()})
		return
	}
	var tok struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresIn    int64  `json:"expiresIn"`
		Domain       string `json:"domain"`
	}
	if err := json.Unmarshal(tokRaw, &tok); err != nil || tok.AccessToken == "" {
		writeJSON(w, http.StatusOK, map[string]any{"done": false, "message": "waiting for login"})
		return
	}

	// 完成：取 uid/nickname（失败不阻塞，仅缺展示名）。
	var acct struct {
		UID          string `json:"uid"`
		EnterpriseID string `json:"enterpriseId"`
		Nickname     string `json:"nickname"`
	}
	if acctRaw, _, err := doJSONWithClientDevice(p.loginClient(), http.MethodGet, epAcct+state, tok.AccessToken, nil, origin, sess.deviceID, sess.deviceName); err == nil {
		_ = json.Unmarshal(acctRaw, &acct)
	}
	if acct.UID == "" {
		writeErr(w, http.StatusBadGateway, "login done but no uid（token 已发但账号信息获取失败，请重试）")
		return
	}
	// UID 来自上游响应，未经校验就用于拼文件名会被路径穿越利用
	// （filepath.Join("./auths", "workbuddy-../../evil.json") → auths/evil.json）。
	// UID 是腾讯侧账号标识，实测为 UUID（十六进制与连字符），故只放行 [A-Za-z0-9_-]。
	if !validUID(acct.UID) {
		writeErr(w, http.StatusBadGateway, "上游返回的 uid 含非法字符，拒绝落盘（防路径穿越）")
		return
	}

	// 凭证落盘（嵌套形，与 auths/ 目录既有格式一致）→ 热加载进池。
	if err := os.MkdirAll(p.cfg.AuthDir, 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, "mkdir auth dir: "+err.Error())
		return
	}
	a := &auth.Auth{
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		ExpiresAt:    time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix(),
		Domain:       tok.Domain,
		UID:          acct.UID,
		EnterpriseID: acct.EnterpriseID,
		Nickname:     acct.Nickname,
		DeviceID:     sess.deviceID,
		DeviceName:   sess.deviceName,
		FilePath:     filepath.Join(p.cfg.AuthDir, fmt.Sprintf("workbuddy-%s.json", acct.UID)),
	}
	// global 登录：落盘 auth.realm=global（Realm() 按此判域；不写则依赖 domain 后缀回落）。
	if sess.realm == "global" {
		if _, err := auth.BackfillRealmFor(a, "global"); err != nil {
			writeErr(w, http.StatusInternalServerError, "set realm: "+err.Error())
			return
		}
	} else {
		// CN 也显式补 realm 键（幂等），让 auth 文件形态统一（与 LoadDir 存量迁移对齐）。
		_, _ = a.BackfillRealm()
	}
	if err := p.cfg.Pool.InstallLogin(a); err != nil {
		writeErr(w, http.StatusInternalServerError, "save auth: "+err.Error())
		return
	}

	p.cfg.Pool.Revive(acct.UID) // 全新登录 = 人工恢复口径：清掉旧号遗留的禁用/冷却/熔断
	if p.cfg.Upstream != nil {
		p.cfg.Upstream.ClearResourceScanPause()
	}
	// 可用账号集变了：立即失效积分构成缓存，避免 5 分钟 TTL 内页面仍显示旧集合。
	p.invalidatePackagesCache()

	// 顺带签到 + 余额刷新（幂等；失败不影响登录结果，只体现在返回字段里）。
	// realm 分支：CN 走 DailyCheckin；global 无 CN 签到体系，改为注册激活 + trial 领取
	// （D4 门控同 scheduler：CN 任务端点对 global 不发起任何调用）。
	checkinMsg := ""
	ckStatus := ""
	remain := int64(-1)
	total := int64(0)
	if sess.realm == "global" {
		// 注册激活（幂等）：region required 时自动补地区（白名单首个，HK）后重新激活。
		// 失败不阻断登录结果（auth 已落盘），只在返回字段里体现。
		if activated, err := p.cfg.Upstream.GlobalCompleteRegistration(a); err != nil {
			checkinMsg = "注册激活失败: " + err.Error()
			log.Printf("panel: global 注册激活 uid=%s: %v", acct.UID, err)
		} else if activated {
			log.Printf("panel: global 注册激活 uid=%s 完成", acct.UID)
		}
		// trial 加油包（幂等 14051 = 已领过，非错误）。
		if claimed, err := p.cfg.Upstream.ClaimTrial(a); err != nil {
			checkinMsg = joinMsg(checkinMsg, "trial 领取失败: "+err.Error())
			log.Printf("panel: global trial uid=%s: %v", acct.UID, err)
		} else if claimed {
			log.Printf("panel: global trial uid=%s 已领", acct.UID)
		}
	} else {
		ckStatus = "ok"
		if err := p.cfg.Upstream.DailyCheckin(a); err != nil {
			if upstream.IsAlreadyCheckin(err) {
				// 幂等「今天已签到」= 已签语义，不是登录失败：不进错误提示。
				ckStatus = "already"
				checkinMsg = "今天已签到"
			} else {
				ckStatus = "fail"
				checkinMsg = err.Error()
			}
		}
		// 热加载即落「今日已签」标记（与 scheduler.CheckinAll 同口径）：
		// 否则面板卡片要等到下一轮排程才知道这个号今天已经签过。
		if ckStatus != "fail" {
			p.cfg.Pool.NoteCheckin(acct.UID, ckStatus)
		}
	}
	// 初始余额改走带到期明细的接口：新号入池立刻带上快过期积分与最早到期信息，
	// 面板的到期提醒不必等首轮余额刷新。失败回落 UserResource（只补余额，不丢登录结果）。
	if detail, derr := p.cfg.Upstream.ResourceDetail(a); derr == nil && detail != nil {
		remain, total = detail.Remain, detail.Size
		pkgs := make([]pool.PackageItem, 0, len(detail.PackageList))
		for _, pkg := range detail.PackageList {
			pkgs = append(pkgs, pool.PackageItem{Remain: pkg.Remain, Expire: pkg.Expire})
		}
		p.cfg.Pool.UpdateResourceDetail(acct.UID, detail.Remain, detail.EarliestExpire,
			detail.Urgent24hRemain, detail.Urgent72hRemain, pkgs...)
		p.cfg.Pool.ReenableIfCredits(acct.UID, detail.Remain, detail.Size)
	} else if rm, tt, err := p.cfg.Upstream.UserResource(a); err == nil {
		remain, total = rm, tt
		p.cfg.Pool.ReenableIfCredits(acct.UID, rm, tt)
	}

	p.loginMu.Lock()
	delete(p.logins, state)
	p.loginMu.Unlock()
	log.Printf("panel: 新账号已热加载 uid=%s nickname=%q realm=%s（免重启生效）", acct.UID, acct.Nickname, sess.realm)
	writeJSON(w, http.StatusOK, map[string]any{
		"done":            true,
		"uid":             acct.UID,
		"nickname":        acct.Nickname,
		"realm":           sess.realm,
		"credits":         remain,
		"credits_total":   total,
		"checkin_message": checkinMsg,
	})
}

// joinMsg 拼接 login 完成后的提示消息（多段用「；」连接，空段跳过）。
func joinMsg(parts ...string) string {
	out := ""
	for _, s := range parts {
		if s == "" {
			continue
		}
		if out != "" {
			out += "；"
		}
		out += s
	}
	return out
}

// loginRegions 返回 global 注册可选地区（panel 前端选地区弹窗用；CN 不调用）。
// 未持账号时返回白名单静态兜底（前端只读展示，不依赖上游）。
func (p *Panel) loginRegions(w http.ResponseWriter, r *http.Request) {
	// 静态白名单（对齐国际版 web 展示集）：面板前端只读展示，无需账号态。
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"regions": []map[string]string{
			{"code": "HK", "name": "Hong Kong"},
			{"code": "MO", "name": "Macao"},
			{"code": "SG", "name": "Singapore"},
			{"code": "TH", "name": "Thailand"},
			{"code": "PH", "name": "Philippines"},
			{"code": "MY", "name": "Malaysia"},
			{"code": "ID", "name": "Indonesia"},
		},
	})
}
