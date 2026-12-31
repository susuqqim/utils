package scheduler

import (
	"net/http"
	"strings"
	"testing"
	"workbuddy2api/internal/pool"
)

func TestBalanceBatchStopsOnFirstRevocation(t *testing.T) {
	stub := newP0Stub()
	stub.on("/get-user-resource", func(_ int32, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token", error_description="Session has been revoked, please login again"`)
		w.WriteHeader(401)
		_, _ = w.Write([]byte("<html>401 Authorization Required</html>"))
	})
	srv := stub.server()
	defer srv.Close()
	p := pool.New("")
	for _, name := range []string{"testA", "testB", "testC", "testD", "testE"} {
		p.Add(p0Account(name, p0FarExpiry))
	}
	up := p0Client(srv)
	var events []string
	up.OnAuthEvent = func(uid, kind, ref string) { events = append(events, kind) }
	s := New(Config{Pool: p, Upstream: up})
	if !up.BeginResourceScan() {
		t.Fatal("failed to start asset sync")
	}
	if s.RunBalanceRefreshNow() || stub.count("/get-user-resource") != 0 {
		t.Fatal("overlapping balance scan")
	}
	up.EndResourceScan()
	if s.RunBalanceRefreshNow() || s.RunBalanceRefreshNow() {
		t.Fatal("revocation must interrupt scan")
	}
	if !up.ResourceScanPaused() || up.BeginResourceScan() {
		t.Fatal("asset sync did not honor pause")
	}
	disabled := 0
	for _, st := range p.List() {
		if st.Disabled {
			disabled++
		}
	}
	if disabled != 1 || stub.count("/get-user-resource") != 1 || stub.count("/token/refresh") != 0 || len(events) != 1 || !strings.Contains(events[0], "余额同步") {
		t.Fatalf("disabled=%d calls=%d events=%v", disabled, stub.count("/get-user-resource"), events)
	}
}

func TestLateBalanceRevocationDoesNotPauseFreshLogin(t *testing.T) {
	p := pool.New("")
	p.Add(p0Account("test", p0FarExpiry))
	stub := newP0Stub()
	stub.on("/get-user-resource", func(_ int32, w http.ResponseWriter, _ *http.Request) {
		newLogin := p0Account("test", p0FarExpiry)
		newLogin.AccessToken = "new-login"
		p.Add(newLogin)
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token", error_description="Session has been revoked, please login again"`)
		w.WriteHeader(401)
	})
	srv := stub.server()
	defer srv.Close()
	up := p0Client(srv)
	s := New(Config{Pool: p, Upstream: up})
	if !s.RunBalanceRefreshNow() || up.ResourceScanPaused() {
		t.Fatal("stale login paused scan")
	}
	if st, _ := p.Status("test"); st.Disabled {
		t.Fatal("fresh login was disabled")
	}
}

func TestManualBalanceRefreshAndClearPause(t *testing.T) {
	p := pool.New("")
	p.Add(p0Account("okA", p0FarExpiry))
	stub := newP0Stub()
	stub.on("/get-user-resource", func(_ int32, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"remain":500,"total":1000}}`))
	})
	srv := stub.server()
	defer srv.Close()
	up := p0Client(srv)
	s := New(Config{Pool: p, Upstream: up})

	// Pause automatic scans after a revocation.
	up.PauseResourceScans("badX", "会话心跳")
	if s.RunBalanceRefreshNow() {
		t.Fatal("background scan must stay paused")
	}
	// Explicit manual refresh from panel must still work on healthy accounts.
	if !s.RunBalanceRefreshManual() || stub.count("/get-user-resource") != 1 {
		t.Fatalf("manual refresh should succeed while background paused, calls=%d", stub.count("/get-user-resource"))
	}
	// Re-login clears the background pause.
	up.ClearResourceScanPause()
	if up.ResourceScanPaused() || !s.RunBalanceRefreshNow() || stub.count("/get-user-resource") != 2 {
		t.Fatalf("clear pause should re-enable background scan, calls=%d", stub.count("/get-user-resource"))
	}
}
