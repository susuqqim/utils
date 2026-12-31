package upstream

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

func TestDeviceTokenPerAccountIsolationAndPriority(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "u1.txt"), []byte("tok-dir-u1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "default.txt"), []byte("tok-dir-default\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Client{DeviceTokenFile: dir, DeviceToken: "tok-cfg"}
	c.RefreshDeviceTokenCache()

	u1 := &auth.Auth{UID: "u1", AccessToken: "at1", DeviceToken: "tok-auth-u1"}
	u2 := &auth.Auth{UID: "u2", AccessToken: "at2"}
	uBad := &auth.Auth{UID: "ubad", AccessToken: "at3", DeviceToken: "bad token with space"}

	// Per-account dir file beats auth.DeviceToken and global config.
	if got := c.resolveDeviceToken(u1); got != "tok-dir-u1" {
		t.Fatalf("u1 dir token = %q want tok-dir-u1", got)
	}
	// Per-account memory push beats per-account dir file.
	if err := c.PutDeviceToken("u1", "tok-push-u1", time.Minute); err != nil {
		t.Fatalf("PutDeviceToken u1: %v", err)
	}
	if got := c.resolveDeviceToken(u1); got != "tok-push-u1" {
		t.Fatalf("u1 push token = %q want tok-push-u1", got)
	}
	// Another account falls back to config, then global push when pushed.
	if got := c.resolveDeviceToken(u2); got != "tok-cfg" {
		t.Fatalf("u2 config token = %q want tok-cfg", got)
	}
	if err := c.PutDeviceToken("", "tok-push-global", time.Minute); err != nil {
		t.Fatalf("PutDeviceToken global: %v", err)
	}
	if got := c.resolveDeviceToken(u2); got != "tok-push-global" {
		t.Fatalf("u2 global push = %q want tok-push-global", got)
	}
	// Invalid account-level token must NOT fall back to global push/config.
	if got := c.resolveDeviceToken(uBad); got != "" {
		t.Fatalf("invalid account token fell back to %q", got)
	}
	// Global realm skips shared global push by default, honors explicit per-account push.
	ug := &auth.Auth{UID: "ug", AccessToken: "atg", Domain: "www.workbuddy.ai"}
	if got := c.resolveDeviceToken(ug); got != "" {
		t.Fatalf("global account should skip shared global token by default, got %q", got)
	}
	if err := c.PutDeviceToken("ug", "tok-push-ug", time.Minute); err != nil {
		t.Fatal(err)
	}
	if got := c.resolveDeviceToken(ug); got != "tok-push-ug" {
		t.Fatalf("global per-account push = %q want tok-push-ug", got)
	}
	c.ClearDeviceToken("ug", false)
	c.SetDeviceTokenIntl(true)
	if got := c.resolveDeviceToken(ug); got != "tok-push-global" {
		t.Fatalf("global with DeviceTokenIntl=true = %q want tok-push-global", got)
	}
	// Redacted status must never expose token string.
	st := c.DeviceTokenStatus()
	raw, _ := json.Marshal(st)
	if strings.Contains(string(raw), "tok-push") || !st.GlobalPushActive || st.AccountPushCount != 1 || st.FileMode != "dir" {
		t.Fatalf("unexpected redacted status: %s", raw)
	}
}

func TestChatHeadersInjectsIdentityHeaders(t *testing.T) {
	c := &Client{}
	a := &auth.Auth{UID: "uid-513", EnterpriseID: "ent-9", AccessToken: "at-1"}
	req, _ := http.NewRequest(http.MethodPost, "https://copilot.tencent.com/v2/chat/completions", nil)
	c.ChatHeaders(req, a, "", ChatMeta{})
	if got := req.Header.Get("X-Auth-Method"); got != "bearer" {
		t.Fatalf("X-Auth-Method = %q want bearer", got)
	}
	raw, err := base64.StdEncoding.DecodeString(req.Header.Get("X-Userinfo"))
	if err != nil {
		t.Fatalf("decode X-Userinfo: %v", err)
	}
	var info map[string]string
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("unmarshal X-Userinfo: %v", err)
	}
	if info["uin"] != "uid-513" || info["owner_uin"] != "ent-9" || info["token_source"] != "bearer" {
		t.Fatalf("unexpected X-Userinfo: %+v", info)
	}
}

func TestSessionReportAndHeartbeatLifecycle(t *testing.T) {
	var reports, heartbeats atomic.Int32
	var gotDevID, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case sessionReportPath:
			reports.Add(1)
			gotDevID = r.Header.Get("X-Device-Id")
			gotMethod = r.Header.Get("X-Auth-Method")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		case sessionHeartbeatPath:
			n := heartbeats.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_, _ = w.Write([]byte(`{"code":0,"data":{"next_heartbeat_seconds":120}}`))
				return
			}
			w.Header().Set("Www-Authenticate", `Bearer error="invalid_token", error_description="Session has been revoked, please login again"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`<html>401</html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL}
	a := &auth.Auth{UID: "u-hb", AccessToken: "at-1", DeviceID: "dev-fixed-1", DeviceName: "Windows%20PC"}

	delay, snap, err := c.SendSessionHeartbeat(context.Background(), a, 30*time.Second)
	if err != nil {
		t.Fatalf("first heartbeat: %v", err)
	}
	if delay != 120*time.Second || snap.State != "active" || !snap.Reported || reports.Load() != 1 {
		t.Fatalf("unexpected first heartbeat: delay=%v snap=%+v reports=%d", delay, snap, reports.Load())
	}
	if gotDevID != "dev-fixed-1" || gotMethod != "bearer" {
		t.Fatalf("report headers devID=%q method=%q", gotDevID, gotMethod)
	}

	// Second heartbeat returns 401 -> stops immediately and does not re-report.
	_, snap2, err := c.SendSessionHeartbeat(context.Background(), a, 30*time.Second)
	if err == nil || !RequiresLogin(err) || !snap2.Stopped || snap2.State != "revoked" || reports.Load() != 1 {
		t.Fatalf("expected revoked stop: err=%v snap=%+v reports=%d", err, snap2, reports.Load())
	}
}

func TestSessionHeartbeat404BacksOffWithoutStopping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`not found`))
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL}
	a := &auth.Auth{UID: "u-404", AccessToken: "at-1"}
	delay, snap, err := c.SendSessionHeartbeat(context.Background(), a, 30*time.Second)
	if err == nil || delay != sessionUnsupportedBackoff || snap.Stopped || snap.State != "unsupported" {
		t.Fatalf("expected 404 backoff: delay=%v snap=%+v err=%v", delay, snap, err)
	}
}
