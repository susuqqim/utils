package upstream

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
)

func TestParseProxyURL(t *testing.T) {
	valid := []struct {
		name       string
		raw        string
		wantNil    bool
		wantScheme string
		wantHost   string
	}{
		{name: "empty", raw: "", wantNil: true},
		{name: "whitespace_only", raw: "   \t  ", wantNil: true},
		{name: "http", raw: "http://127.0.0.1:7890", wantScheme: "http", wantHost: "127.0.0.1:7890"},
		{name: "https_uppercase_scheme", raw: "HTTPS://proxy.example.com:8443", wantScheme: "https", wantHost: "proxy.example.com:8443"},
		{name: "socks5", raw: "socks5://127.0.0.1:1080", wantScheme: "socks5", wantHost: "127.0.0.1:1080"},
		{name: "socks5h", raw: "socks5h://proxy.example.com:1080", wantScheme: "socks5h", wantHost: "proxy.example.com:1080"},
		{name: "with_userinfo", raw: "http://user:pass@127.0.0.1:8080", wantScheme: "http", wantHost: "127.0.0.1:8080"},
		{name: "no_port", raw: "http://proxy.example.com", wantScheme: "http", wantHost: "proxy.example.com"},
		{name: "trimmed_valid", raw: "  http://127.0.0.1:8080  ", wantScheme: "http", wantHost: "127.0.0.1:8080"},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			u, err := ParseProxyURL(tc.raw)
			if err != nil {
				t.Fatalf("ParseProxyURL(%q) unexpected error: %v", tc.raw, err)
			}
			if tc.wantNil {
				if u != nil {
					t.Fatalf("ParseProxyURL(%q) = %v, want nil", tc.raw, u)
				}
				return
			}
			if u == nil {
				t.Fatalf("ParseProxyURL(%q) = nil, want non-nil", tc.raw)
			}
			if u.Scheme != tc.wantScheme {
				t.Errorf("scheme=%q want %q", u.Scheme, tc.wantScheme)
			}
			if u.Host != tc.wantHost {
				t.Errorf("host=%q want %q", u.Host, tc.wantHost)
			}
		})
	}

	invalid := []struct {
		name string
		raw  string
	}{
		{name: "unsupported_ftp", raw: "ftp://127.0.0.1:21"},
		{name: "missing_scheme", raw: "127.0.0.1:7890"},
		{name: "missing_host", raw: "http://"},
		{name: "missing_host_with_port", raw: "http://:8080"},
		{name: "port_too_high", raw: "http://127.0.0.1:99999"},
		{name: "port_zero", raw: "http://127.0.0.1:0"},
		{name: "inner_whitespace", raw: "http://127.0.0.1: 7890"},
		{name: "control_char_newline", raw: "http://127.0.0.1:7890\nfoo"},
		{name: "control_char_del", raw: "http://127.0.0.1:7890\x7f"},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			u, err := ParseProxyURL(tc.raw)
			if err == nil {
				t.Fatalf("ParseProxyURL(%q) succeeded with %v, want error", tc.raw, u)
			}
		})
	}
}

func TestSetProxyURL(t *testing.T) {
	t.Run("routes_real_http_request_through_proxy", func(t *testing.T) {
		var proxyHits atomic.Int32
		var gotTarget atomic.Value
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxyHits.Add(1)
			gotTarget.Store(r.RequestURI)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("via-proxy"))
		}))
		defer proxySrv.Close()

		c := New()
		if err := c.SetProxyURL(proxySrv.URL); err != nil {
			t.Fatalf("SetProxyURL(%q): %v", proxySrv.URL, err)
		}

		// Use a non-routable target host so the request only succeeds if routed through proxySrv.
		resp, err := c.HTTP.Get("http://upstream.invalid/ping")
		if err != nil {
			t.Fatalf("HTTP.Get via proxy failed: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if string(body) != "via-proxy" {
			t.Fatalf("body=%q want %q", string(body), "via-proxy")
		}
		if proxyHits.Load() != 1 {
			t.Fatalf("proxyHits=%d want 1", proxyHits.Load())
		}
		if got, _ := gotTarget.Load().(string); got != "http://upstream.invalid/ping" {
			t.Fatalf("proxy saw RequestURI=%q want %q", got, "http://upstream.invalid/ping")
		}
	})

	t.Run("reset_to_empty_restores_ProxyFromEnvironment", func(t *testing.T) {
		c := New()
		tr := c.HTTP.Transport.(*http.Transport)
		wantPtr := reflect.ValueOf(http.ProxyFromEnvironment).Pointer()

		if err := c.SetProxyURL("http://127.0.0.1:7890"); err != nil {
			t.Fatalf("SetProxyURL: %v", err)
		}
		if reflect.ValueOf(tr.Proxy).Pointer() == wantPtr {
			t.Fatal("expected tr.Proxy to differ from ProxyFromEnvironment after SetProxyURL")
		}
		if err := c.SetProxyURL(""); err != nil {
			t.Fatalf("SetProxyURL empty: %v", err)
		}
		if gotPtr := reflect.ValueOf(tr.Proxy).Pointer(); gotPtr != wantPtr {
			t.Fatalf("after reset, tr.Proxy ptr=%x want http.ProxyFromEnvironment ptr=%x", gotPtr, wantPtr)
		}
	})

	t.Run("socks5h_normalizes_to_socks5_on_transport", func(t *testing.T) {
		c := New()
		if err := c.SetProxyURL("socks5h://user:pass@127.0.0.1:1080"); err != nil {
			t.Fatalf("SetProxyURL socks5h: %v", err)
		}
		tr := c.HTTP.Transport.(*http.Transport)
		req, _ := http.NewRequest(http.MethodGet, "https://example.com/test", nil)
		got, err := tr.Proxy(req)
		if err != nil {
			t.Fatalf("tr.Proxy: %v", err)
		}
		if got == nil {
			t.Fatal("tr.Proxy returned nil")
		}
		if got.Scheme != "socks5" {
			t.Fatalf("normalized scheme=%q want %q", got.Scheme, "socks5")
		}
		if got.Host != "127.0.0.1:1080" {
			t.Fatalf("host=%q want %q", got.Host, "127.0.0.1:1080")
		}
	})
}
