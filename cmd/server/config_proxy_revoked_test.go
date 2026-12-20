package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseConfigProxyURLAndRevokedRotateMax(t *testing.T) {
	t.Run("valid_proxy_urls", func(t *testing.T) {
		for _, raw := range []string{
			`{"upstream":{"proxy_url":""}}`,
			`{"upstream":{"proxy_url":"http://127.0.0.1:7890"}}`,
			`{"upstream":{"proxy_url":"https://user:pass@proxy.example.com:8443"}}`,
			`{"upstream":{"proxy_url":"socks5://127.0.0.1:1080"}}`,
			`{"upstream":{"proxy_url":"socks5h://127.0.0.1:1080"}}`,
		} {
			cfg, err := ParseConfig([]byte(raw))
			if err != nil {
				t.Fatalf("ParseConfig(%s) unexpected error: %v", raw, err)
			}
			if cfg == nil {
				t.Fatalf("ParseConfig(%s) returned nil", raw)
			}
		}
	})

	t.Run("invalid_proxy_urls_rejected", func(t *testing.T) {
		for _, raw := range []string{
			`{"upstream":{"proxy_url":"ftp://127.0.0.1:21"}}`,
			`{"upstream":{"proxy_url":"http://"}}`,
			`{"upstream":{"proxy_url":"http://127.0.0.1:99999"}}`,
			`{"upstream":{"proxy_url":"http://127.0.0.1: 7890"}}`,
		} {
			if _, err := ParseConfig([]byte(raw)); err == nil {
				t.Fatalf("ParseConfig(%s) succeeded, want error", raw)
			}
		}
	})

	t.Run("negative_revoked_rotate_max_rejected", func(t *testing.T) {
		if _, err := ParseConfig([]byte(`{"pool":{"revoked_rotate_max":-1}}`)); err == nil {
			t.Fatal("negative pool.revoked_rotate_max should be rejected")
		}
	})

	t.Run("non_negative_revoked_rotate_max_accepted", func(t *testing.T) {
		cfg, err := ParseConfig([]byte(`{"pool":{"revoked_rotate_max":2}}`))
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		if cfg.Pool.RevokedRotateMax != 2 {
			t.Fatalf("RevokedRotateMax=%d want 2", cfg.Pool.RevokedRotateMax)
		}
	})

	t.Run("env_overrides", func(t *testing.T) {
		t.Setenv("WB2A_UPSTREAM_PROXY_URL", "socks5h://127.0.0.1:1080")
		t.Setenv("WB2A_REVOKED_ROTATE_MAX", "3")

		cfgPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"upstream":{"proxy_url":"http://127.0.0.1:7890"},"pool":{"revoked_rotate_max":1}}`), 0o600); err != nil {
			t.Fatalf("write temp config: %v", err)
		}
		cfg, err := Load(cfgPath)
		if err != nil {
			t.Fatalf("Load with env overrides: %v", err)
		}
		if cfg.Upstream.ProxyURL != "socks5h://127.0.0.1:1080" {
			t.Fatalf("ProxyURL=%q want socks5h://127.0.0.1:1080", cfg.Upstream.ProxyURL)
		}
		if cfg.Pool.RevokedRotateMax != 3 {
			t.Fatalf("RevokedRotateMax=%d want 3", cfg.Pool.RevokedRotateMax)
		}
	})

	t.Run("env_override_invalid_values_rejected", func(t *testing.T) {
		t.Run("bad_proxy_env", func(t *testing.T) {
			t.Setenv("WB2A_UPSTREAM_PROXY_URL", "ftp://bad.invalid:21")
			cfgPath := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(cfgPath, []byte(`{}`), 0o600); err != nil {
				t.Fatalf("write temp config: %v", err)
			}
			if _, err := Load(cfgPath); err == nil {
				t.Fatal("invalid WB2A_UPSTREAM_PROXY_URL should be rejected")
			}
		})
		t.Run("negative_revoked_rotate_max_env", func(t *testing.T) {
			t.Setenv("WB2A_REVOKED_ROTATE_MAX", "-2")
			cfgPath := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(cfgPath, []byte(`{}`), 0o600); err != nil {
				t.Fatalf("write temp config: %v", err)
			}
			if _, err := Load(cfgPath); err == nil {
				t.Fatal("negative WB2A_REVOKED_ROTATE_MAX should be rejected")
			}
		})
	})
}
