// session_heartbeat.go 可选的官方桌面端会话上报与定时心跳循环（默认关闭）。
//
// 开启后每 15 秒巡检到期账号，每轮最多串行处理 3 个账号；
// 遇 401/明确撤销立即停机（明确撤销时按 CurrentLogin+sentToken 校验安全停用账号，绝不触发刷新）；
// 遇 404/501 退避 30 分钟、遇网络/5xx 临时错误指数退避，均不误停账号。
package scheduler

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/gosafe"
	"workbuddy2api/internal/logfmt"
	"workbuddy2api/internal/upstream"
)

const (
	sessionHeartbeatTick          = 15 * time.Second
	sessionHeartbeatBatch         = 3
	defaultHeartbeatMinSpan       = 60 * time.Second
	sessionHeartbeatWaveWindow    = 5 * time.Minute
	sessionHeartbeatWaveThreshold = 2
	sessionHeartbeatWavePause     = 15 * time.Minute
)

type sessionHeartbeatState struct {
	mu              sync.Mutex
	enabled         bool
	minInterval     time.Duration
	cnOnly          bool
	recentRevokes   []time.Time
	wavePausedUntil time.Time
}

// SetSessionHeartbeat 热更新桌面端会话心跳开关与参数（面板保存配置时调用）。
func (s *Scheduler) SetSessionHeartbeat(enabled bool, minInterval time.Duration, cnOnly bool) {
	if s == nil {
		return
	}
	if minInterval <= 0 {
		minInterval = defaultHeartbeatMinSpan
	}
	s.hb.mu.Lock()
	s.hb.enabled = enabled
	s.hb.minInterval = minInterval
	s.hb.cnOnly = cnOnly
	s.hb.mu.Unlock()
	poke(s.rearmHeartbeat)
}

func (s *Scheduler) sessionHeartbeatSettings() (enabled bool, minInterval time.Duration, cnOnly bool) {
	s.hb.mu.Lock()
	defer s.hb.mu.Unlock()
	d := s.hb.minInterval
	if d <= 0 {
		d = defaultHeartbeatMinSpan
	}
	return s.hb.enabled, d, s.hb.cnOnly
}

// StartSessionHeartbeat 启动后台会话心跳协程（默认关闭时静默待命，热开启后立即生效）。
func (s *Scheduler) StartSessionHeartbeat(ctx context.Context) {
	go gosafe.Do("scheduler session heartbeat", func() {
		var logged bool
		for {
			enabled, minInterval, cnOnly := s.sessionHeartbeatSettings()
			if enabled != logged {
				if enabled {
					log.Printf("scheduler: 桌面端会话心跳已启用（最小间隔 %s，仅国内版=%v）", minInterval, cnOnly)
				} else if logged {
					log.Printf("scheduler: 桌面端会话心跳已关闭")
				}
				logged = enabled
			}
			if !enabled {
				select {
				case <-ctx.Done():
					return
				case <-s.rearmHeartbeat:
					continue
				}
			}
			timer := time.NewTimer(sessionHeartbeatTick)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-s.rearmHeartbeat:
				timer.Stop()
			case <-timer.C:
				gosafe.Loop("session heartbeat sweep", func() {
					s.RunSessionHeartbeatOnce(ctx)
				})
			}
		}
	})
}

func (s *Scheduler) heartbeatWavePaused(now time.Time) bool {
	s.hb.mu.Lock()
	defer s.hb.mu.Unlock()
	return !s.hb.wavePausedUntil.IsZero() && now.Before(s.hb.wavePausedUntil)
}

func (s *Scheduler) recordHeartbeatRevoke(now time.Time) (paused bool, count int) {
	s.hb.mu.Lock()
	defer s.hb.mu.Unlock()
	cutoff := now.Add(-sessionHeartbeatWaveWindow)
	kept := s.hb.recentRevokes[:0]
	for _, ts := range s.hb.recentRevokes {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now)
	s.hb.recentRevokes = kept
	if len(kept) >= sessionHeartbeatWaveThreshold {
		s.hb.wavePausedUntil = now.Add(sessionHeartbeatWavePause)
		return true, len(kept)
	}
	return false, len(kept)
}

// RunSessionHeartbeatOnce 执行一轮到期的桌面端会话心跳（串行、单轮最多 3 个账号）。
// 单号收到 401 仅停用该号并暂停全池批量余额扫描，不误停其他健康账号的心跳；
// 仅当 5 分钟内连续 ≥2 个账号在心跳中确认撤销时，才触发全池心跳波次熔断 15 分钟。
func (s *Scheduler) RunSessionHeartbeatOnce(ctx context.Context) int {
	if s == nil || s.cfg.Pool == nil || s.cfg.Upstream == nil {
		return 0
	}
	enabled, minInterval, cnOnly := s.sessionHeartbeatSettings()
	if !enabled || s.heartbeatWavePaused(time.Now()) {
		return 0
	}
	now := time.Now().Unix()
	sent := 0
	for _, st := range s.cfg.Pool.List() {
		if sent >= sessionHeartbeatBatch {
			break
		}
		if ctx.Err() != nil || s.heartbeatWavePaused(time.Now()) {
			break
		}
		if st.Disabled || st.Paused || s.penalized(st.UID) {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || !s.cfg.Pool.CurrentLogin(a) || a.AccessTokenValue() == "" {
			continue
		}
		if cnOnly && a.IsGlobal() {
			continue
		}
		cur := a.SessionPresence()
		if cur.Stopped {
			continue
		}
		if cur.NextHeartbeatAt > 0 && now < cur.NextHeartbeatAt {
			continue
		}
		s.runHeartbeatForAccount(ctx, a, minInterval)
		sent++
	}
	return sent
}

// ProbeSession 对单个账号执行一次显式桌面端会话上报/心跳探测（面板手动按钮调用）。
func (s *Scheduler) ProbeSession(ctx context.Context, uid string) (auth.SessionPresence, error) {
	if s == nil || s.cfg.Pool == nil || s.cfg.Upstream == nil {
		return auth.SessionPresence{}, fmt.Errorf("scheduler unavailable")
	}
	a := s.cfg.Pool.AuthByUID(uid)
	if a == nil {
		return auth.SessionPresence{}, fmt.Errorf("account not found")
	}
	if !s.cfg.Pool.CurrentLogin(a) {
		return a.SessionPresence(), fmt.Errorf("account disabled or inactive")
	}
	_, minInterval, _ := s.sessionHeartbeatSettings()
	err := s.runHeartbeatForAccount(ctx, a, minInterval)
	return a.SessionPresence(), err
}

func (s *Scheduler) runHeartbeatForAccount(ctx context.Context, a *auth.Auth, minInterval time.Duration) error {
	sentToken := a.AccessTokenValue()
	_, _, err := s.cfg.Upstream.SendSessionHeartbeat(ctx, a, minInterval)
	if err == nil {
		return nil
	}
	if upstream.RequiresLogin(err) || upstream.IsSessionRevoked(err) {
		if s.cfg.Pool.DisableCurrentSession(a, sentToken) {
			s.cfg.Upstream.PauseResourceScans(a.UID, "会话心跳")
			log.Printf("WARN: [heartbeat] uid=%s 会话已撤销，已停止心跳并停用（%v），请重新登录", logfmt.UID8(a.UID), err)
			if paused, count := s.recordHeartbeatRevoke(time.Now()); paused {
				log.Printf("WARN: [heartbeat] 短时间连续 %d 个账号会话撤销，暂停全池会话心跳 %s", count, sessionHeartbeatWavePause)
			}
		}
		return err
	}
	log.Printf("heartbeat %s: %v", logfmt.Label(a.UID, a.Nickname), err)
	return err
}
