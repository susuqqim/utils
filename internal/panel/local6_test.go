package panel

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/scheduler"
	"workbuddy2api/internal/upstream"
)

func TestDeviceTokenPushAPIAndRedaction(t *testing.T) {
	up := upstream.New()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "acct-1", AccessToken: "at-1", ExpiresAt: 9999999999})
	pn := New(Config{Pool: p, Upstream: up})

	// Push per-account token.
	req := httptest.NewRequest(http.MethodPut, "/panel/api/accounts/acct-1/device_token",
		strings.NewReader(`{"token":"v3:secret-per-account-token","ttl_seconds":300}`))
	rec := httptest.NewRecorder()
	pn.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT per-account status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Push global token.
	req2 := httptest.NewRequest(http.MethodPut, "/panel/api/device_token",
		strings.NewReader(`{"token":"v3:secret-global-token","ttl_seconds":300}`))
	rec2 := httptest.NewRecorder()
	pn.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("PUT global status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	// GET redacted status must not leak raw token.
	recGet := httptest.NewRecorder()
	pn.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/panel/api/device_token", nil))
	if recGet.Code != http.StatusOK || strings.Contains(recGet.Body.String(), "secret-") {
		t.Fatalf("GET status leaked or failed: code=%d body=%s", recGet.Code, recGet.Body.String())
	}
	var st upstream.DeviceTokenStatusView
	if err := json.Unmarshal(recGet.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.GlobalPushActive || st.AccountPushCount != 1 {
		t.Fatalf("unexpected status: %+v", st)
	}

	// Reject non-ASCII token.
	recBad := httptest.NewRecorder()
	pn.ServeHTTP(recBad, httptest.NewRequest(http.MethodPut, "/panel/api/device_token",
		strings.NewReader(`{"token":"bad token with spaces"}`)))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid token, got %d", recBad.Code)
	}

	// Clear all.
	recDel := httptest.NewRecorder()
	pn.ServeHTTP(recDel, httptest.NewRequest(http.MethodDelete, "/panel/api/device_token?all=1", nil))
	if recDel.Code != http.StatusOK {
		t.Fatalf("DELETE all status=%d", recDel.Code)
	}
	if got := up.DeviceTokenStatus(); got.GlobalPushActive || got.AccountPushCount != 0 {
		t.Fatalf("expected cleared slots: %+v", got)
	}
}

func TestLoginPersistsDeviceIDAndSendsLoginDeviceToken(t *testing.T) {
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"status":1}}`))
	}))
	defer upSrv.Close()

	var mu sync.Mutex
	var stateChanID, stateDT, tokenDT, stateDevID string
	rt := loginRTFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		switch {
		case strings.Contains(r.URL.Path, "/auth/state"):
			stateChanID = r.Header.Get("X-Custom-Channel-Id")
			stateDT = r.Header.Get("X-Device-Token")
			stateDevID = r.Header.Get("X-Device-Id")
		case strings.Contains(r.URL.Path, "/auth/token"):
			tokenDT = r.Header.Get("X-Device-Token")
		}
		mu.Unlock()
		var body string
		switch {
		case strings.Contains(r.URL.Path, "/auth/state"):
			body = `{"code":0,"data":{"state":"st-a","authUrl":"https://auth.example/st-a"}}`
		case strings.Contains(r.URL.Path, "/auth/token"):
			body = `{"code":0,"data":{"accessToken":"at-a","refreshToken":"rt-a","expiresIn":3600}}`
		case strings.Contains(r.URL.Path, "/login/account"):
			body = `{"code":0,"data":{"uid":"uid-plan-a","nickname":"user-a"}}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	up := &upstream.Client{HTTP: upSrv.Client(), BillingBaseCN: upSrv.URL, ChatBaseCN: upSrv.URL}
	if err := up.PutDeviceToken("", "v3:login-dt", 0); err != nil {
		t.Fatal(err)
	}
	authDir := t.TempDir()
	p := pool.New("")
	sch := scheduler.New(scheduler.Config{Pool: p, Upstream: up})
	pn := New(Config{Pool: p, Upstream: up, Scheduler: sch, AuthDir: authDir, LoginTransport: rt})

	// Start login.
	rec1 := httptest.NewRecorder()
	pn.ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/panel/api/login/start", bytes.NewReader([]byte(`{"realm":"cn"}`))))
	if rec1.Code != http.StatusOK {
		t.Fatalf("login/start %d %s", rec1.Code, rec1.Body.String())
	}

	// Poll login.
	rec2 := httptest.NewRecorder()
	pn.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/panel/api/login/poll?state=st-a", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("login/poll %d %s", rec2.Code, rec2.Body.String())
	}
	if stateChanID != cnCustomChannelID || stateDT != "v3:login-dt" || tokenDT != "v3:login-dt" || stateDevID == "" {
		t.Fatalf("headers chan=%q stateDT=%q tokenDT=%q devID=%q", stateChanID, stateDT, tokenDT, stateDevID)
	}

	// Verify persisted device_id in auth file on disk.
	raw, err := os.ReadFile(filepath.Join(authDir, "workbuddy-uid-plan-a.json"))
	if err != nil {
		t.Fatalf("read persisted auth: %v", err)
	}
	loaded, err := auth.Parse(raw)
	if err != nil {
		t.Fatalf("parse persisted auth: %v", err)
	}
	if loaded.DeviceIDValue() != stateDevID || loaded.DeviceNameValue() == "" {
		t.Fatalf("persisted device_id=%q want %q, name=%q", loaded.DeviceIDValue(), stateDevID, loaded.DeviceNameValue())
	}

	// Manual session_probe endpoint works.
	rec3 := httptest.NewRecorder()
	pn.ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/panel/api/accounts/uid-plan-a/session_probe", nil))
	if rec3.Code != http.StatusOK {
		t.Fatalf("session_probe status=%d body=%s", rec3.Code, rec3.Body.String())
	}
}
