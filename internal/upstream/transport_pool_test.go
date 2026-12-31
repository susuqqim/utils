package upstream

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"workbuddy2api/internal/auth"
)

func TestPerAccountTransportIsolation(t *testing.T) {
	var mu sync.Mutex
	addrsByUID := map[string][]string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := r.Header.Get("X-User-Id")
		mu.Lock()
		addrsByUID[uid] = append(addrsByUID[uid], r.RemoteAddr)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"data":{"next_heartbeat_seconds":60}}`)
	}))
	defer srv.Close()

	c := New()
	c.ChatBaseCN = srv.URL

	a1 := &auth.Auth{UID: "acct-1", AccessToken: "tok-1"}
	a2 := &auth.Auth{UID: "acct-2", AccessToken: "tok-2"}

	// Each account fires two requests sequentially; same account should reuse its own
	// Keep-Alive TCP socket, while a different account must NEVER reuse a1's socket.
	for i := 0; i < 2; i++ {
		if _, _, err := c.SendSessionHeartbeat(context.Background(), a1, 60); err != nil {
			t.Fatalf("a1 call %d failed: %v", i, err)
		}
	}
	for i := 0; i < 2; i++ {
		if _, _, err := c.SendSessionHeartbeat(context.Background(), a2, 60); err != nil {
			t.Fatalf("a2 call %d failed: %v", i, err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(addrsByUID["acct-1"]) < 2 || len(addrsByUID["acct-2"]) < 2 {
		t.Fatalf("unexpected call counts: a1=%v a2=%v", addrsByUID["acct-1"], addrsByUID["acct-2"])
	}
	a1Addr := addrsByUID["acct-1"][0]
	for _, addr := range addrsByUID["acct-1"][1:] {
		if addr != a1Addr {
			t.Errorf("same account a1 did not reuse its own keep-alive conn: %v", addrsByUID["acct-1"])
		}
	}
	a2Addr := addrsByUID["acct-2"][0]
	if a2Addr == a1Addr {
		t.Fatalf("cross-account TCP connection reuse detected! a1=%s a2=%s", a1Addr, a2Addr)
	}
	for _, addr := range addrsByUID["acct-2"][1:] {
		if addr != a2Addr {
			t.Errorf("same account a2 did not reuse its own keep-alive conn: %v", addrsByUID["acct-2"])
		}
	}

	// Closing a1's transport must force a fresh TCP connection on next call while leaving a2 intact.
	c.CloseAccountTransport(a1.UID)
	mu.Unlock()
	if _, _, err := c.SendSessionHeartbeat(context.Background(), a1, 60); err != nil {
		t.Fatalf("a1 after close failed: %v", err)
	}
	if _, _, err := c.SendSessionHeartbeat(context.Background(), a2, 60); err != nil {
		t.Fatalf("a2 after a1 close failed: %v", err)
	}
	mu.Lock()
	if got := addrsByUID["acct-1"][len(addrsByUID["acct-1"])-1]; got == a1Addr {
		t.Errorf("expected fresh TCP conn for a1 after CloseAccountTransport, still got %s", got)
	}
	if got := addrsByUID["acct-2"][len(addrsByUID["acct-2"])-1]; got != a2Addr {
		t.Errorf("closing a1 transport must not disturb a2 keep-alive conn: got %s want %s", got, a2Addr)
	}
}

func TestPerAccountTransportSetProxyResetsPool(t *testing.T) {
	c := New()
	a1 := &auth.Auth{UID: "acct-proxy-1"}
	cli1 := c.httpClientFor(a1, c.HTTP)
	cli2 := c.httpClientFor(a1, c.HTTP)
	if cli1.Transport != cli2.Transport {
		t.Fatal("expected same account to receive cached isolated transport")
	}
	if err := c.SetProxyURL(""); err != nil {
		t.Fatalf("SetProxyURL failed: %v", err)
	}
	cli3 := c.httpClientFor(a1, c.HTTP)
	if cli3.Transport == cli1.Transport {
		t.Fatal("expected SetProxyURL to reset per-account cached transports")
	}
}
