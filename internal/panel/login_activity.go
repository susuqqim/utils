package panel

import (
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
)

// Expose only fixed status fields. The corresponding account identifiers
// already belong to this authenticated overview. Never serialize auth.Auth.
type loginView struct {
	Device      string               `json:"device"`
	DeviceIDSet bool                 `json:"device_id_set"`
	State       string               `json:"state"`
	Consecutive int                  `json:"consecutive"`
	Threshold   int                  `json:"threshold"`
	Refresh     auth.RefreshActivity `json:"refresh"`
	Session     auth.SessionPresence `json:"session"`
}

func (p *Panel) loginActivity(accounts []pool.Status) map[string]loginView {
	result := make(map[string]loginView, len(accounts))
	for _, s := range accounts {
		a := p.cfg.Pool.AuthByUID(s.UID)
		if a == nil {
			continue
		}
		v := loginView{
			Device:      p.cfg.Upstream.DeviceStatus(a),
			DeviceIDSet: a.DeviceIDValue() != "",
			Refresh:     a.RefreshActivity(),
			Session:     a.SessionPresence(),
			Consecutive: p.cfg.Pool.SessionDeadFails(s.UID),
			Threshold:   pool.SessionDeadThreshold(),
		}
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
