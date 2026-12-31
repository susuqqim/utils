package monitor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"workbuddy2api/internal/pool"
)

func TestStateTransitionsAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "monitor.json")
	count := 0
	notify := func(string, string) error { count++; return nil }
	m := New(path, notify)
	ac := []pool.Status{{UID: "deadbeefsecret", Disabled: true, DisabledReason: "12153 session dead"}, {UID: "ababababsecret"}}
	m.observe(ac)
	if count != 0 || len(m.View().Events) != 0 {
		t.Fatal("baseline notification")
	}
	ac[1].Disabled = true
	ac[1].DisabledReason = "session revoked (re-login required)"
	m.observe(ac)
	m.observe(ac)
	m.save()
	b, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(b), "secret") {
		t.Fatal("unsafe or missing persistence")
	}
	m = New(path, notify)
	m.observe(ac)
	if count != 1 || len(m.View().Events) != 1 {
		t.Fatal("duplicate or lost event")
	}
	ac[1].Disabled = false
	m.observe(ac)
	if count != 1 || len(m.View().Events) != 2 {
		t.Fatal("recovery")
	}
	for i := 0; i < 120; i++ {
		ac[0].Disabled = !ac[0].Disabled
		m.observe(ac)
	}
	if len(m.View().Events) != 100 {
		t.Fatal("unbounded events")
	}
}
func TestSlowStream(t *testing.T) {
	m := New("", nil)
	calls := make(chan bool, 3)
	m.probe = func() []Probe { calls <- true; return []Probe{{Route: "test", First: 25}} }
	ctx, tr := m.Begin(context.Background(), "model", "abcdef123456")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(": heartbeat\n\ndata: OK\n\n")) }))
	defer srv.Close()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rc := tr.Response(res.Body, 200)
	tr.mu.Lock()
	tr.row.At = tr.row.At.Add(-11 * time.Second)
	tr.mu.Unlock()
	tr.record(true, false)
	if !m.View().Last.Pending || m.Check() {
		t.Fatal("missing pending or duplicate probe")
	}
	buf := make([]byte, 1)
	var got strings.Builder
	for {
		n, e := rc.Read(buf)
		got.Write(buf[:n])
		if e != nil {
			break
		}
	}
	rc.Close()
	if got.String() != ": heartbeat\n\ndata: OK\n\n" {
		t.Fatal("stream changed")
	}
	for i := 0; i < 100 && m.View().Checking; i++ {
		time.Sleep(time.Millisecond)
	}
	v := m.View()
	if len(calls) != 1 || len(v.Slow) != 1 || v.Slow[0].Pending || len(v.Slow[0].Network) != 1 || !strings.Contains(v.Last.Reason, "流式") || v.Last.First < 0 || v.Last.Written < 0 {
		t.Fatalf("%+v", v)
	}
}
func TestFastStreamAndFailure(t *testing.T) {
	m := New("", nil)
	_, tr := m.Begin(context.Background(), "model", "test")
	rc := tr.Response(io.NopCloser(strings.NewReader("data: hello\n")), 200)
	io.ReadAll(rc)
	rc.Close()
	if m.View().Last.Reason != "首帧正常" || len(m.View().Slow) != 0 {
		t.Fatal("fast stream")
	}
	_, tr = m.Begin(context.Background(), "model", "test")
	tr.Response(nil, 401)
	if m.View().Last.Reason != "上游认证失败" {
		t.Fatal("401")
	}
}
func TestProbePrivacy(t *testing.T) {
	for _, s := range []string{"remote.example:80", "user:key@localhost:80", "localhost:8080/a", "localhost"} {
		if loopbackProxy(s) != nil {
			t.Fatal(s)
		}
	}
	if loopbackProxy("127.0.0.1:10808") == nil {
		t.Fatal("local proxy")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("unexpected request")
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	p := testRoute(srv.Client(), "test", srv.URL)
	if p.Status != 204 || p.First < 0 || p.TCP < 0 {
		t.Fatal(p)
	}
}
