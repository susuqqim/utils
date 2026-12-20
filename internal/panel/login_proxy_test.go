package panel

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type loginRoundTripFunc func(*http.Request) (*http.Response, error)

func (f loginRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestLoginStartUsesInjectedLoginTransport verifies that configuring LoginTransport on
// panel.Config routes /panel/api/login/start through LoginTransport rather than global loginHTTP.
func TestLoginStartUsesInjectedLoginTransport(t *testing.T) {
	var hits atomic.Int32
	var gotURL atomic.Value
	customRT := loginRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		hits.Add(1)
		gotURL.Store(r.URL.String())
		body := `{"code":0,"data":{"state":"st-proxy-1","authUrl":"https://www.codebuddy.cn/login?state=st-proxy-1","loginUrl":"https://www.codebuddy.cn/login?state=st-proxy-1"}}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	p := New(Config{
		Version:        "test",
		APIKey:         "k",
		LoginTransport: customRT,
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/login/start", strings.NewReader(`{"realm":"cn"}`))
	req.Header.Set("Authorization", "Bearer k")
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", rec.Code, rec.Body.String())
	}
	if hits.Load() != 1 {
		t.Fatalf("LoginTransport hits=%d want 1", hits.Load())
	}
	if u, _ := gotURL.Load().(string); !strings.Contains(u, "/v2/plugin/auth/state") {
		t.Fatalf("unexpected upstream URL %q", u)
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp["state"] != "st-proxy-1" {
		t.Fatalf("state=%v want st-proxy-1", resp["state"])
	}
}
