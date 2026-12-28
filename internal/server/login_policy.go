package server

import (
	"errors"
	"log"
	"net/http"
	"time"
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/logfmt"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

type loginOutcome int

const (
	policyApplied loginOutcome = iota
	loginReplaced
	loginRevoked
	refreshUnavailable
)

// Use the login that actually issued this request. A late HTTP or SSE error
// must not refresh, disable or increment the wave counter of a new login.
func (h *Handler) applyAttemptPolicy(a *auth.Auth, token string, key [32]byte, kind upstream.ErrKind, body, model, challenge string) loginOutcome {
	if kind != upstream.ErrAuthInvalid && kind != upstream.ErrSessionDead {
		h.applyErrorPolicy(a.UID, kind, body, model)
		return policyApplied
	}
	p := h.cfg.Pool
	if !p.CurrentLogin(a) || a.AccessTokenValue() != token {
		return loginReplaced
	}
	e := &upstream.Error{Kind: kind, Msg: body, Challenge: challenge}
	if upstream.RequiresLogin(e) || (kind == upstream.ErrSessionDead && upstream.IsSessionRevoked(e)) {
		h.stopRevokedLogin(a, token, key)
		return loginRevoked
	}
	if kind == upstream.ErrSessionDead {
		p.DisableLoginIfCurrent(a, token, "12153 session dead")
		return policyApplied
	}
	// A generic invalid access token may still be recoverable. The upstream
	// client deduplicates refreshes and caches failures for 30 seconds.
	if a.RefreshTokenValue() == "" {
		if upstream.IsSessionRevoked(e) {
			h.stopRevokedLogin(a, token, key)
			return loginRevoked
		}
		p.DisableLoginIfCurrent(a, token, "401 invalid_token (missing refresh token)")
		return policyApplied
	}
	err := h.cfg.Upstream.RefreshAfter401For(a, token)
	if !p.CurrentLogin(a) || (err != nil && a.AccessTokenValue() != token) {
		if upstream.IsSessionRevoked(err) || upstream.IsSessionRevoked(e) {
			h.stopRevokedLogin(a, token, key)
		}
		return loginReplaced
	}
	if err == nil {
		log.Printf("[pool] 401 uid=%s refresh 成功", logfmt.UID8(a.UID))
		return policyApplied
	}
	if upstream.IsSessionRevoked(err) || upstream.IsSessionRevoked(e) {
		h.stopRevokedLogin(a, token, key)
		return loginRevoked
	}
	var response *upstream.Error
	if errors.As(err, &response) {
		switch response.Kind {
		case upstream.ErrSessionDead:
			if response.ClaimSessionFailure() {
				p.NoteSessionDeadIfCurrent(a, token)
			}
			return policyApplied
		case upstream.ErrAuthInvalid:
			if response.Status == http.StatusUnauthorized {
				p.DisableLoginIfCurrent(a, token, "401 invalid_token (refresh failed)")
				return policyApplied
			}
		}
	}
	// Timeouts, proxy errors, overload, malformed replies and transport
	// failures do not establish that the account has been revoked.
	h.pauseRefresh(a, key)
	return refreshUnavailable
}

func transientRefreshError(err error) bool {
	var response *upstream.Error
	if !errors.As(err, &response) {
		return true
	}
	return response.Status >= 500 || response.Status == http.StatusRequestTimeout || response.Status == http.StatusTooManyRequests || response.Kind == upstream.ErrGatewayAuth
}

func (h *Handler) pauseRefresh(a *auth.Auth, key [32]byte) {
	h.blockTurn(key, stoppedTurn{uid: a.UID, until: time.Now().Add(refreshBackoff), transient: true})
	h.cfg.Pool.Cooldown(a.UID, pool.CoolSoft, refreshBackoff, "refresh temporarily unavailable")
	log.Printf("WARN: [pool] uid=%s refresh 暂时不可用，停止本次请求，未停用账号", logfmt.UID8(a.UID))
}
