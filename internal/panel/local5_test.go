package panel

import (
	"net/http/httptest"
	"strings"
	"testing"
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/upstream"
)

func TestLocal5OverviewNoCredentialsOrNetwork(t *testing.T) {
	a := &auth.Auth{UID: "testA", AccessToken: "access-must-stay-private", RefreshToken: "refresh-must-stay-private", DeviceToken: "device-must-stay-private"}
	b := &auth.Auth{UID: "testB", AccessToken: "dummy"}
	p, pl := newStatsPanel(&upstream.Client{}, a, b)
	for _, event := range []string{"attempt", "joined", "cached", "failed", "stale", "unsafe-must-stay-private"} {
		a.TrackRefresh(event)
	}
	v := p.loginActivity(pl.List())
	if v[a.UID].Refresh.Attempts != 1 || v[a.UID].Refresh.Failed != 1 || v[b.UID].Refresh.Attempts != 0 || v[a.UID].Device != "账号 · 格式正常" {
		t.Fatal("bad login activity")
	}
	if !pl.DisableCurrentSession(a, a.AccessTokenValue()) {
		t.Fatal("disable")
	}
	req := httptest.NewRequest("GET", "/panel/api/overview", nil)
	req.Header.Set("Authorization", "Bearer k")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "login_activity") || !strings.Contains(body, "会话已撤销") || strings.Contains(body, "must-stay-private") {
		t.Fatalf("unsafe/incomplete overview HTTP %d", rec.Code)
	}
	if a.RefreshActivity().Attempts != 1 || b.RefreshActivity().Attempts != 0 {
		t.Fatal("overview triggered a refresh")
	}
}
