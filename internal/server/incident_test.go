package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/monitor"
)

func TestOldRefreshCannotOverwritePanelLogin(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "account.json")
	old := &auth.Auth{UID: "demo-account", AccessToken: "access-before", RefreshToken: "rt-before", FilePath: filename, ExpiresAt: 9999999999}
	fresh := &auth.Auth{UID: old.UID, AccessToken: "access-login", RefreshToken: "rt-login", FilePath: filename, ExpiresAt: 9999999999}
	p := testPoolWith(old)
	if err := p.InstallLogin(old); err != nil {
		t.Fatal(err)
	}
	calls := 0
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		calls++
		if err := p.InstallLogin(fresh); err != nil {
			t.Fatal(err)
		}
		return 200, `{"code":0,"data":{"accessToken":"access-late","refreshToken":"rt-late","expiresIn":86400}}`, nil
	})
	up.CurrentLogin = p.CurrentLogin
	up.SaveRefresh = p.SaveRefresh
	_ = up.RefreshAfter401(old)
	if old.AccessTokenValue() != "access-late" {
		t.Fatal("did not simulate late refresh")
	}
	raw, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := auth.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if stored.AccessTokenValue() != "access-login" || stored.RefreshTokenValue() != "rt-login" || !p.CurrentLogin(fresh) {
		t.Fatal("login overwritten")
	}
	if up.RefreshToken(old) == nil || calls != 1 {
		t.Fatal("superseded credential sent again")
	}
}

func TestUpstreamRevokedIsNotLocalKeyFailure(t *testing.T) {
	m := monitor.New("", nil)
	calls := 0
	up := fakeUpstreamHdr(t, func(r *http.Request) (int, string, http.Header) {
		calls++
		return 401, gwHTML401, http.Header{"Www-Authenticate": {`Bearer error="invalid_token", error_description="Session has been revoked, please login again"`}, "X-Request-Id": {"abcde123-1234-1234-1234-1234567890ab"}}
	})
	up.OnAuthEvent = m.AuthEvent
	p := testPoolWith(&auth.Auth{UID: "demo-account", AccessToken: "access", RefreshToken: "refresh", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up, APIKey: "test-local", DistinguishUpstreamAuth: true})
	send := func(key string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`))
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if rec := send("wrong"); rec.Code != 401 || calls != 0 {
		t.Fatal("local authentication changed")
	}
	rec := send("test-local")
	if rec.Code != 424 || openAIErrorCode(t, rec.Body.Bytes()) != "session_revoked" || rec.Header().Get("X-Should-Retry") != "false" || calls != 1 {
		t.Fatalf("status=%d calls=%d", rec.Code, calls)
	}
	if v := m.View(); len(v.Auth) != 1 || !strings.Contains(v.Auth[0].Change, "abcde123-") {
		t.Fatal("missing upstream incident")
	}
	m.AuthEvent("demo-account", "test", "Bearer private")
	if strings.Contains(m.View().Auth[0].Change, "private") {
		t.Fatal("unsafe data")
	}
}
