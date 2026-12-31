// session_presence.go 对齐官方 WorkBuddy 桌面端 5.13.x/5.14.x 会话在线协议：
//   - POST /v2/plugin/auth/sessions/report     （按当前登录实例一次性上报每号独立设备标识）
//   - POST /v2/plugin/auth/sessions/heartbeat  （可选定时心跳，遵守服务端 next_heartbeat_seconds）
//
// 默认关闭，仅在用户显式启用 schedule.session_heartbeat_enabled 或在面板手动触发单号探测时调用。
// 遇到 401/明确撤销立刻停机直至重新登录，绝不循环轰炸或触发无效 refresh；
// 遇到 404/501 退避 30 分钟，临时网络/5xx 故障指数退避，均不误停账号。
package upstream

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"time"

	"workbuddy2api/internal/auth"
)

const (
	sessionReportPath         = "/v2/plugin/auth/sessions/report"
	sessionHeartbeatPath      = "/v2/plugin/auth/sessions/heartbeat"
	sessionHeartbeatMinSec    = 10
	sessionHeartbeatMaxSec    = 3600
	sessionUnsupportedBackoff = 1800 * time.Second
	sessionTransientBase      = 30 * time.Second
	sessionTransientMax       = 300 * time.Second
	sessionPresenceTimeout    = 15 * time.Second
)

// SessionDeviceID 返回账号用于 sessions/report 的稳定设备 ID：
// 优先使用登录时持久化落盘的 auth.DeviceID；老 auth 文件缺省时按 UID 确定性派生 RFC 4122 形态 UUID，
// 避免多账号撞车，也避免重启漂移（且不改写老文件）。
func SessionDeviceID(a *auth.Auth) string {
	if a == nil {
		return ""
	}
	if id := strings.TrimSpace(a.DeviceIDValue()); id != "" {
		return id
	}
	if a.UID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("wb2api-session-device:" + a.UID))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// SessionDeviceName 返回账号的 URL 编码设备名，优先复用登录时保存的 DeviceName。
func SessionDeviceName(a *auth.Auth) string {
	if a != nil {
		if name := strings.TrimSpace(a.DeviceNameValue()); name != "" {
			return name
		}
	}
	switch runtime.GOOS {
	case "windows":
		return "Windows%20PC"
	case "darwin":
		return "MacBook%20Pro"
	default:
		return "Linux%20PC"
	}
}

func (c *Client) sessionPresenceHeaders(req *http.Request, a *auth.Auth, includeDeviceReport bool) {
	c.BillingHeaders(req, a)
	c.injectAttribution(req, a)
	c.injectIdentityHeaders(req, a)
	if includeDeviceReport {
		if devID := SessionDeviceID(a); devID != "" {
			req.Header.Set("X-Device-Id", devID)
			req.Header.Set("X-Channel-Device-Id", devID)
		}
		if devName := SessionDeviceName(a); devName != "" {
			req.Header.Set("X-Device-Name", devName)
		}
	}
}

func (c *Client) doSessionPresence(ctx context.Context, a *auth.Auth, path string, includeDeviceReport bool) (json.RawMessage, error) {
	if c == nil || a == nil {
		return nil, fmt.Errorf("nil client or auth")
	}
	if c.CurrentLogin != nil && !c.CurrentLogin(a) {
		return nil, fmt.Errorf("session no longer active")
	}
	if a.AccessTokenValue() == "" {
		return nil, fmt.Errorf("missing access token")
	}
	callCtx, cancel := context.WithTimeout(ctx, sessionPresenceTimeout)
	defer cancel()
	url := strings.TrimRight(c.chatBase(a), "/") + path
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, url, bytes.NewReader([]byte("{}")))
	if err != nil {
		return nil, err
	}
	c.sessionPresenceHeaders(req, a, includeDeviceReport)
	client := c.httpClientFor(a, c.HTTP)
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := c.doRetryTLS(client, req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized && c.OnAuthEvent != nil {
		ref := resp.Header.Get("X-Request-Id")
		if ref == "" {
			ref = resp.Header.Get("X-TC-RequestId")
		}
		c.OnAuthEvent(a.UID, "会话心跳收到 401", ref)
	}
	data, _, perr := parseJSONResponse(resp)
	return data, perr
}

// ReportSession 发送一次官方桌面端会话上报（POST /v2/plugin/auth/sessions/report）。
func (c *Client) ReportSession(ctx context.Context, a *auth.Auth) error {
	if a == nil {
		return fmt.Errorf("nil auth")
	}
	_, err := c.doSessionPresence(ctx, a, sessionReportPath, true)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	a.UpdateSessionPresence(func(p *auth.SessionPresence) {
		p.Reported = true
		p.ReportedAt = now
		if p.State == "" || p.State == "idle" {
			p.State = "reported"
		}
	})
	return nil
}

// SendSessionHeartbeat 执行桌面端会话上报（按需一次性）+ 一次心跳，返回建议下次间隔与状态。
// 绝不因 404/501/临时错误误停账号；遇 401 或明确撤销立即把本登录实例标为 Stopped。
func (c *Client) SendSessionHeartbeat(ctx context.Context, a *auth.Auth, minInterval time.Duration) (time.Duration, auth.SessionPresence, error) {
	if a == nil {
		return 0, auth.SessionPresence{}, fmt.Errorf("nil auth")
	}
	if minInterval < time.Duration(sessionHeartbeatMinSec)*time.Second {
		minInterval = time.Duration(sessionHeartbeatMinSec) * time.Second
	}
	if minInterval > time.Duration(sessionHeartbeatMaxSec)*time.Second {
		minInterval = time.Duration(sessionHeartbeatMaxSec) * time.Second
	}

	now := time.Now()
	cur := a.SessionPresence()
	if !cur.Reported {
		if rerr := c.ReportSession(ctx, a); rerr != nil {
			if delay, snap, handled := handlePresenceError(a, now, rerr, "会话上报"); handled {
				return delay, snap, rerr
			}
			// 非致命上报失败不阻塞尝试心跳（服务端可能仅开放 heartbeat 端点）。
		}
	}

	data, err := c.doSessionPresence(ctx, a, sessionHeartbeatPath, false)
	if err != nil {
		delay, snap, _ := handlePresenceError(a, now, err, "会话心跳")
		return delay, snap, err
	}

	serverSec := parseNextHeartbeatSeconds(data)
	delay := minInterval
	if serverSec > 0 {
		sd := time.Duration(serverSec) * time.Second
		if sd > delay {
			delay = sd
		}
	}
	nextAt := now.Add(delay)
	a.UpdateSessionPresence(func(p *auth.SessionPresence) {
		p.State = "active"
		p.Failures = 0
		p.Stopped = false
		p.LastHeartbeatAt = now.Unix()
		p.NextHeartbeatAt = nextAt.Unix()
		p.IntervalSec = int(delay.Seconds())
		p.LastDetail = fmt.Sprintf("会话正常（下次心跳 %ds）", int(delay.Seconds()))
	})
	return delay, a.SessionPresence(), nil
}

func handlePresenceError(a *auth.Auth, now time.Time, err error, stage string) (time.Duration, auth.SessionPresence, bool) {
	var ue *Error
	isAuth401 := errors.As(err, &ue) && (ue.Status == http.StatusUnauthorized || ue.Kind == ErrAuthInvalid || ue.Kind == ErrSessionDead)
	if isAuth401 || RequiresLogin(err) || IsSessionRevoked(err) {
		a.UpdateSessionPresence(func(p *auth.SessionPresence) {
			p.State = "revoked"
			p.Stopped = true
			p.NextHeartbeatAt = 0
			p.LastDetail = stage + "返回 401，已停止心跳，请检查登录状态"
		})
		return 0, a.SessionPresence(), true
	}
	if errors.As(err, &ue) && (ue.Status == http.StatusNotFound || ue.Status == http.StatusNotImplemented) {
		nextAt := now.Add(sessionUnsupportedBackoff)
		a.UpdateSessionPresence(func(p *auth.SessionPresence) {
			p.State = "unsupported"
			p.NextHeartbeatAt = nextAt.Unix()
			p.IntervalSec = int(sessionUnsupportedBackoff.Seconds())
			p.LastDetail = fmt.Sprintf("%s端点暂不支持（HTTP %d），已退避 30 分钟", stage, ue.Status)
		})
		return sessionUnsupportedBackoff, a.SessionPresence(), true
	}
	var backoff time.Duration
	a.UpdateSessionPresence(func(p *auth.SessionPresence) {
		p.Failures++
		step := p.Failures - 1
		if step > 4 {
			step = 4
		}
		backoff = sessionTransientBase << step
		if backoff > sessionTransientMax {
			backoff = sessionTransientMax
		}
		p.State = "error"
		p.NextHeartbeatAt = now.Add(backoff).Unix()
		p.IntervalSec = int(backoff.Seconds())
		p.LastDetail = fmt.Sprintf("%s暂时失败，%ds 后重试", stage, int(backoff.Seconds()))
	})
	return backoff, a.SessionPresence(), false
}

func parseNextHeartbeatSeconds(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return 0
	}
	extract := func(m map[string]any) int {
		if m == nil {
			return 0
		}
		v, ok := m["next_heartbeat_seconds"]
		if !ok {
			v = m["nextHeartbeatSeconds"]
		}
		f, ok := v.(float64)
		if !ok || f <= 0 {
			return 0
		}
		sec := int(f)
		if sec < sessionHeartbeatMinSec {
			sec = sessionHeartbeatMinSec
		}
		if sec > sessionHeartbeatMaxSec {
			sec = sessionHeartbeatMaxSec
		}
		return sec
	}
	if sec := extract(obj); sec > 0 {
		return sec
	}
	if inner, ok := obj["data"].(map[string]any); ok {
		return extract(inner)
	}
	return 0
}
