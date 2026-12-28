// device_token.go 面板设备令牌内存推送 API 与单号桌面会话探测端点。
//
// 路由（均经面板 Bearer api_key 鉴权；写操作全部为 PUT/DELETE/POST，天然受 keyless CSRF 保护）：
//
//	GET    /panel/api/device_token                    脱敏状态（不含令牌正文）
//	PUT    /panel/api/device_token                    全局推送 {"token","ttl_seconds"}
//	DELETE /panel/api/device_token[?all=1]            清全局；all=1 清全局 + 全部按号
//	POST   /panel/api/device_token/refresh            清文件缓存并淘汰过期推送
//	PUT    /panel/api/accounts/{uid}/device_token     按号推送 {"token","ttl_seconds"}
//	DELETE /panel/api/accounts/{uid}/device_token     清按号推送
//	POST   /panel/api/accounts/{uid}/session_probe    手动触发单号桌面会话上报与心跳探测
package panel

import (
	"encoding/json"
	"io"
	"net/http"
	"time"

	"workbuddy2api/internal/upstream"
)

// deviceTokenBodyMax 推送请求体上限 256 KiB（兼容 128 KiB 设备令牌 + JSON 外壳）。
const deviceTokenBodyMax = 256 << 10

type deviceTokenPutBody struct {
	Token      string `json:"token"`
	TTLSeconds *int64 `json:"ttl_seconds"`
}

func (p *Panel) upstreamForDeviceToken(w http.ResponseWriter) *upstream.Client {
	if p.cfg.Upstream == nil {
		writeErr(w, http.StatusNotImplemented, "upstream client unavailable")
		return nil
	}
	return p.cfg.Upstream
}

func decodeDeviceTokenPut(w http.ResponseWriter, r *http.Request) (token string, ttl time.Duration, ok bool) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, deviceTokenBodyMax+1))
	if err != nil || len(raw) > deviceTokenBodyMax {
		writeErr(w, http.StatusBadRequest, "invalid body (max 256 KiB)")
		return "", 0, false
	}
	var req deviceTokenPutBody
	if err := json.Unmarshal(raw, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return "", 0, false
	}
	if req.TTLSeconds != nil {
		if *req.TTLSeconds < 0 || *req.TTLSeconds > 86400 {
			writeErr(w, http.StatusBadRequest, "ttl_seconds out of range (0..86400)")
			return "", 0, false
		}
		ttl = time.Duration(*req.TTLSeconds) * time.Second
	}
	return req.Token, ttl, true
}

func (p *Panel) deviceTokenGet(w http.ResponseWriter, r *http.Request) {
	c := p.upstreamForDeviceToken(w)
	if c == nil {
		return
	}
	writeJSON(w, http.StatusOK, c.DeviceTokenStatus())
}

func (p *Panel) deviceTokenPut(w http.ResponseWriter, r *http.Request) {
	p.deviceTokenPutForUID(w, r, "")
}

func (p *Panel) accountDeviceTokenPut(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if !validUID(uid) {
		writeErr(w, http.StatusBadRequest, "invalid uid")
		return
	}
	p.deviceTokenPutForUID(w, r, uid)
}

func (p *Panel) deviceTokenPutForUID(w http.ResponseWriter, r *http.Request, uid string) {
	c := p.upstreamForDeviceToken(w)
	if c == nil {
		return
	}
	tok, ttl, ok := decodeDeviceTokenPut(w, r)
	if !ok {
		return
	}
	if err := c.PutDeviceToken(uid, tok, ttl); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"scope":     scopeLabel(uid),
		"token_len": len(tok),
		"status":    c.DeviceTokenStatus(),
	})
}

func scopeLabel(uid string) string {
	if uid == "" {
		return "global"
	}
	return "account"
}

func (p *Panel) deviceTokenDelete(w http.ResponseWriter, r *http.Request) {
	c := p.upstreamForDeviceToken(w)
	if c == nil {
		return
	}
	all := r.URL.Query().Get("all") == "1" || r.URL.Query().Get("all") == "true"
	c.ClearDeviceToken("", all)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": c.DeviceTokenStatus()})
}

func (p *Panel) accountDeviceTokenDelete(w http.ResponseWriter, r *http.Request) {
	c := p.upstreamForDeviceToken(w)
	if c == nil {
		return
	}
	uid := r.PathValue("uid")
	if !validUID(uid) {
		writeErr(w, http.StatusBadRequest, "invalid uid")
		return
	}
	c.ClearDeviceToken(uid, false)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": c.DeviceTokenStatus()})
}

func (p *Panel) deviceTokenRefresh(w http.ResponseWriter, r *http.Request) {
	c := p.upstreamForDeviceToken(w)
	if c == nil {
		return
	}
	c.RefreshDeviceTokenCache()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": c.DeviceTokenStatus()})
}

func (p *Panel) accountSessionProbe(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Scheduler == nil {
		writeErr(w, http.StatusNotImplemented, "scheduler not available")
		return
	}
	uid := r.PathValue("uid")
	if !validUID(uid) {
		writeErr(w, http.StatusBadRequest, "invalid uid")
		return
	}
	snap, err := p.cfg.Scheduler.ProbeSession(r.Context(), uid)
	resp := map[string]any{
		"ok":      err == nil,
		"session": snap,
	}
	if err != nil {
		resp["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}
