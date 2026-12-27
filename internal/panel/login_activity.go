package panel

import (
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
)

// Expose only fixed status fields. The corresponding account identifiers
// already belong to this authenticated overview. Never serialize auth.Auth.
type loginView struct {
	Device      string               `json:"device"`
	State       string               `json:"state"`
	Consecutive int                  `json:"consecutive"`
	Threshold   int                  `json:"threshold"`
	Refresh     auth.RefreshActivity `json:"refresh"`
}

func (p *Panel) loginActivity(accounts []pool.Status) map[string]loginView {
	result := make(map[string]loginView, len(accounts))
	for _, s := range accounts {
		a := p.cfg.Pool.AuthByUID(s.UID)
		if a == nil {
			continue
		}
		v := loginView{Device: p.cfg.Upstream.DeviceStatus(a), Refresh: a.RefreshActivity(),
			Consecutive: p.cfg.Pool.SessionDeadFails(s.UID), Threshold: pool.SessionDeadThreshold()}
		switch {
		case s.Disabled && s.DisabledReason == "session revoked (re-login required)":
			v.State = "会话已撤销，请重新登录"
		case s.Disabled:
			v.State = "已停用"
		case s.Paused:
			v.State = "已暂停"
		case s.RenewDead:
			v.State = "不可续期"
		case v.Consecutive > 0:
			v.State = "刷新待确认"
		default:
			v.State = "已启用"
		}
		result[s.UID] = v
	}
	return result
}
