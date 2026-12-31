package scheduler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

func TestSessionHeartbeatOptInAndCNOnlyAndRevocationStop(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("X-User-Id") == "cn-revoked" && r.URL.Path == "/v2/plugin/auth/sessions/heartbeat" {
			w.Header().Set("Www-Authenticate", `Bearer error="invalid_token", error_description="Session has been revoked, please login again"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`<html>401</html>`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"next_heartbeat_seconds":90}}`))
	}))
	defer srv.Close()

	p := pool.New("")
	cnOK := &auth.Auth{UID: "cn-ok", AccessToken: "at-ok", ExpiresAt: 9999999999}
	cnRev := &auth.Auth{UID: "cn-revoked", AccessToken: "at-rev", ExpiresAt: 9999999999}
	gl := &auth.Auth{UID: "gl-1", AccessToken: "at-gl", Domain: "www.workbuddy.ai", ExpiresAt: 9999999999}
	p.Add(cnOK)
	p.Add(cnRev)
	p.Add(gl)

	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, ChatBaseGlobal: srv.URL, GlobalEnabled: true, CurrentLogin: p.CurrentLogin}
	s := New(Config{Pool: p, Upstream: up})

	// Disabled by default -> zero network calls.
	if n := s.RunSessionHeartbeatOnce(context.Background()); n != 0 || hits.Load() != 0 {
		t.Fatalf("disabled heartbeat should not run: n=%d hits=%d", n, hits.Load())
	}

	// Enable cnOnly -> processes CN accounts, skips global.
	s.SetSessionHeartbeat(true, 30*time.Second, true)
	s.RunSessionHeartbeatOnce(context.Background())

	if st, _ := p.Status("cn-revoked"); !st.Disabled {
		t.Fatalf("explicit revocation in heartbeat must disable cn-revoked")
	}
	if !up.ResourceScanPaused() {
		t.Fatalf("explicit revocation in heartbeat must pause resource scans")
	}
	if gl.SessionPresence().LastHeartbeatAt != 0 {
		t.Fatalf("global account should be skipped when cnOnly=true")
	}
	if st, _ := p.Status("cn-ok"); st.Disabled {
		t.Fatalf("healthy cn-ok must remain enabled")
	}
	if cnOK.SessionPresence().LastHeartbeatAt == 0 {
		t.Fatalf("healthy cn-ok must still receive heartbeat even when a sibling account is revoked")
	}
	if s.heartbeatWavePaused(time.Now()) {
		t.Fatalf("single revocation must not trip wave pause")
	}

	// Next tick: force cn-ok due again; single revocation must NOT block healthy account's heartbeat.
	cnOK.UpdateSessionPresence(func(p *auth.SessionPresence) { p.NextHeartbeatAt = 1 })
	if n := s.RunSessionHeartbeatOnce(context.Background()); n != 1 {
		t.Fatalf("expected healthy cn-ok to keep heartbeating after single revocation, sent=%d", n)
	}
}

func TestSessionHeartbeatWavePauseOnTwoRevocations(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v2/plugin/auth/sessions/heartbeat" && (r.Header.Get("X-User-Id") == "rev-1" || r.Header.Get("X-User-Id") == "rev-2") {
			w.Header().Set("Www-Authenticate", `Bearer error="invalid_token", error_description="Session has been revoked, please login again"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`<html>401</html>`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"next_heartbeat_seconds":60}}`))
	}))
	defer srv.Close()

	p := pool.New("")
	rev1 := &auth.Auth{UID: "rev-1", AccessToken: "at-1", ExpiresAt: 9999999999}
	rev2 := &auth.Auth{UID: "rev-2", AccessToken: "at-2", ExpiresAt: 9999999999}
	ok3 := &auth.Auth{UID: "ok-3", AccessToken: "at-3", ExpiresAt: 9999999999}
	p.Add(rev1)
	p.Add(rev2)
	p.Add(ok3)

	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, CurrentLogin: p.CurrentLogin}
	s := New(Config{Pool: p, Upstream: up})
	s.SetSessionHeartbeat(true, 30*time.Second, true)

	// Two revocations inside the wave window must trip wave pause and halt further sweeps.
	s.RunSessionHeartbeatOnce(context.Background())
	if !s.heartbeatWavePaused(time.Now()) {
		t.Fatalf("expected wave pause after 2 revocations within window")
	}
	ok3.UpdateSessionPresence(func(p *auth.SessionPresence) { p.NextHeartbeatAt = 1 })
	if n := s.RunSessionHeartbeatOnce(context.Background()); n != 0 {
		t.Fatalf("wave-paused scheduler must skip heartbeat sweeps, sent=%d", n)
	}
}
