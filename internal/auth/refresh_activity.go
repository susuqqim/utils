package auth

import "time"

// RefreshActivity is process-local. Neither credentials nor response text
// are retained. The whole observation expires with its Auth instance.
type RefreshActivity struct {
	Attempts uint64 `json:"attempts"`
	Joined   uint64 `json:"joined"`
	Cached   uint64 `json:"cached"`
	Stale    uint64 `json:"stale"`
	Success  uint64 `json:"success"`
	Failed   uint64 `json:"failed"`
	Last     string `json:"last"`
	At       int64  `json:"at"`
}

func (a *Auth) RefreshActivity() RefreshActivity {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.activity
}

// Only permit fixed event names. Caller-supplied text must never reach the UI.
func (a *Auth) TrackRefresh(event string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := &a.activity
	switch event {
	case "joined":
		s.Joined++
		return
	case "cached":
		s.Cached++
		return
	case "stale":
		s.Stale++
		return
	case "attempt":
		s.Attempts++
		s.Last = "刷新中"
	case "success":
		s.Success++
		s.Last = "刷新成功"
	case "revoked":
		s.Failed++
		s.Last = "明确撤销"
	case "failed":
		s.Failed++
		s.Last = "刷新失败"
	default:
		return
	}
	s.At = time.Now().Unix()
}

// SessionPresence records process-local official desktop session report and
// heartbeat observations for this Auth instance. Never stores raw credentials.
type SessionPresence struct {
	State           string `json:"state"`
	Reported        bool   `json:"reported"`
	ReportedAt      int64  `json:"reported_at"`
	LastHeartbeatAt int64  `json:"last_heartbeat_at"`
	NextHeartbeatAt int64  `json:"next_heartbeat_at"`
	IntervalSec     int    `json:"interval_sec"`
	Failures        int    `json:"failures"`
	Stopped         bool   `json:"stopped"`
	LastDetail      string `json:"last_detail"`
}

func (a *Auth) SessionPresence() SessionPresence {
	if a == nil {
		return SessionPresence{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.presence
}

func (a *Auth) UpdateSessionPresence(fn func(*SessionPresence)) {
	if a == nil || fn == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	fn(&a.presence)
}
