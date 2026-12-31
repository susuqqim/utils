package server

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"strconv"
	"time"
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/upstream"
)

// A client's next HTTP request may be a retry of the just-revoked turn.
// Retain neither the raw prompt nor any login material. This short-lived
// local guard is separate from the existing realm-wide incident breaker.
type stoppedTurn struct {
	uid       string
	until     time.Time
	transient bool
}

func retryTurnKey(realm, conversation, turn string, body []byte) [32]byte {
	if turn == "" {
		// When there is no text, only match the identical request.
		sum := sha256.Sum256(body)
		turn = string(sum[:])
	}
	return sha256.Sum256([]byte(realm + "\x00" + conversation + "\x00" + turn))
}

// disableRevokedLogin disables the exact login that received a revocation and
// records at most one realm-wide revocation wave event for that login.
func (h *Handler) disableRevokedLogin(a *auth.Auth, token string) bool {
	first := h.cfg.Pool.DisableCurrentSession(a, token)
	if first {
		h.noteRevocation(a)
	}
	return first
}

// guardRevokedTurn records a short local retry guard for replayKey when the
// login that failed is no longer active (either just disabled or already disabled
// by a sibling concurrent request).
func (h *Handler) guardRevokedTurn(a *auth.Auth, token string, key [32]byte) {
	if h.cfg.Pool.AuthByUID(a.UID) == a && !h.cfg.Pool.CurrentLogin(a) && a.AccessTokenValue() == token {
		h.rememberRevoked(key, a.UID)
	}
}

// Each concurrent turn gets its own retry guard. Only the request that
// actually disabled this login counts toward a realm-wide pause.
func (h *Handler) stopRevokedLogin(a *auth.Auth, token string, key [32]byte) bool {
	first := h.disableRevokedLogin(a, token)
	if first || (h.cfg.Pool.AuthByUID(a.UID) == a && !h.cfg.Pool.CurrentLogin(a) && a.AccessTokenValue() == token) {
		h.rememberRevoked(key, a.UID)
	}
	return first
}

// Only inspect an actual error field. A model reply quoting an error or
// a prompt echoed elsewhere in an SSE envelope must not disable a login.
func frameRequiresLogin(raw string) bool {
	var envelope struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal([]byte(raw), &envelope) != nil || len(envelope.Error) == 0 {
		return false
	}
	var info struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(envelope.Error, &info) != nil {
		if json.Unmarshal(envelope.Error, &info.Message) != nil {
			return false
		}
	}
	return upstream.RequiresLogin(&upstream.Error{Kind: upstream.ErrAuthInvalid, Msg: info.Message})
}

const (
	refreshBackoff      = 30 * time.Second
	revokedTurnGuardTTL = 20 * time.Second
)

func (h *Handler) rememberRevoked(key [32]byte, uid string) {
	h.blockTurn(key, stoppedTurn{uid: uid, until: time.Now().Add(revokedTurnGuardTTL)})
}
func (h *Handler) blockTurn(key [32]byte, stop stoppedTurn) {
	now := time.Now()
	h.restrictMu.Lock()
	defer h.restrictMu.Unlock()
	if h.stoppedTurns == nil {
		h.stoppedTurns = make(map[[32]byte]stoppedTurn)
	}
	var oldest [32]byte
	var first time.Time
	for k, m := range h.stoppedTurns {
		if !now.Before(m.until) {
			delete(h.stoppedTurns, k)
			continue
		}
		if first.IsZero() || m.until.Before(first) {
			first = m.until
			oldest = k
		}
	}
	if _, exists := h.stoppedTurns[key]; !exists && len(h.stoppedTurns) >= 256 {
		delete(h.stoppedTurns, oldest)
	}
	if prior, ok := h.stoppedTurns[key]; ok && !prior.transient && stop.transient {
		return // A late timeout cannot downgrade an explicit revocation.
	}
	h.stoppedTurns[key] = stop
}

func (h *Handler) rejectStoppedTurn(w http.ResponseWriter, key [32]byte) int {
	h.restrictMu.Lock()
	m, ok := h.stoppedTurns[key]
	if ok && !time.Now().Before(m.until) {
		delete(h.stoppedTurns, key)
		ok = false
	}
	h.restrictMu.Unlock()
	if !ok {
		return 0
	}
	if m.transient {
		writeRefreshUnavailable(w, time.Until(m.until))
		return http.StatusServiceUnavailable
	}
	// A user may already have signed back in. Respect a restored login,
	// but removing a revoked account alone must not forward a stale retry.
	if a := h.cfg.Pool.AuthByUID(m.uid); a != nil && h.cfg.Pool.CurrentLogin(a) {
		h.restrictMu.Lock()
		if h.stoppedTurns[key] == m {
			delete(h.stoppedTurns, key)
		}
		h.restrictMu.Unlock()
		return 0
	}
	w.Header().Set("X-Should-Retry", "false")
	writeOpenAIError(w, h.revokedStatus(), "session_revoked", "该轮请求的登录会话已被上游撤销，已在本机停止重试，请重新登录。")
	return h.revokedStatus()
}

func writeRefreshUnavailable(w http.ResponseWriter, d time.Duration) {
	seconds := max(1, int((d+time.Second-1)/time.Second))
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	writeOpenAIError(w, http.StatusServiceUnavailable, "upstream_refresh_unavailable", "上游登录刷新暂时不可用，本次请求已停止，账号未停用。请稍后再试。")
}
