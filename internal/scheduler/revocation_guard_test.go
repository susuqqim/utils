package scheduler

import (
	"net/http"
	"testing"
	"workbuddy2api/internal/pool"
)

func TestBalanceExplicitRevocationStopsBeforeRefresh(t *testing.T) {
	for _, rt := range []string{"rt", ""} {
		t.Run("rt-"+rt, func(t *testing.T) {
			stub := newP0Stub()
			stub.on("/token/refresh", func(_ int32, w http.ResponseWriter, _ *http.Request) { p0WriteRevoked(w) })
			stub.on("/get-user-resource", func(_ int32, w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="copilot", error="invalid_token", error_description="Session has been revoked, please login again"`)
				w.WriteHeader(401)
				_, _ = w.Write([]byte("<html>401 Authorization Required</html>"))
			})
			srv := stub.server()
			defer srv.Close()
			p := pool.New("")
			a := p0Account("u1", p0FarExpiry)
			a.RefreshToken = rt
			p.Add(a)
			s := New(Config{Pool: p, Upstream: p0Client(srv)})
			s.RunBalanceRefreshNow()
			st, _ := p.Status("u1")
			if !st.Disabled || stub.count("/token/refresh") != 0 || stub.count("/get-user-resource") != 1 {
				t.Fatalf("disabled=%v refresh=%d balance=%d", st.Disabled, stub.count("/token/refresh"), stub.count("/get-user-resource"))
			}
		})
	}
}
