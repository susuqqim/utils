package main

import (
	"os"
	"path/filepath"
	"testing"
)

// 默认开启：生产缺省走 gzip；显式 false 才是关闭。
func TestDefaultGzipChatBodyEnabled(t *testing.T) {
	if !Default().Features.GzipChatBody {
		t.Fatal("Default().Features.GzipChatBody 必须为 true")
	}
}

// 旧配置里没有 gzip_chat_body 键时必须保留默认 true（JSON 覆盖语义，不清零）。
func TestParseConfigOmittingGzipKeepsDefaultTrue(t *testing.T) {
	c, err := ParseConfig([]byte(`{"api_key":"k"}`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if !c.Features.GzipChatBody {
		t.Fatal("缺省 gzip_chat_body 键应保持 true")
	}
}

// 显式 false 关闭。
func TestParseConfigExplicitFalseDisablesGzip(t *testing.T) {
	c, err := ParseConfig([]byte(`{"api_key":"k","features":{"gzip_chat_body":false}}`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if c.Features.GzipChatBody {
		t.Fatal("显式 gzip_chat_body=false 应关闭")
	}
}

// 显式 true 开启（覆盖「默认已 true」的可读性回归）。
func TestParseConfigExplicitTrueEnablesGzip(t *testing.T) {
	c, err := ParseConfig([]byte(`{"api_key":"k","features":{"gzip_chat_body":true}}`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if !c.Features.GzipChatBody {
		t.Fatal("显式 gzip_chat_body=true 应开启")
	}
}

// env=false 必须能关掉默认开启的 gzip。
func TestGzipChatBodyEnvFalseOverridesDefault(t *testing.T) {
	t.Setenv("WB2A_GZIP_CHAT_BODY", "false")
	c, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Features.GzipChatBody {
		t.Fatal("WB2A_GZIP_CHAT_BODY=false 应关闭 gzip")
	}
}

// env=true 必须能覆盖配置文件里的显式 false（启动/热重载都以 env 后的 cfg 为准）。
func TestGzipChatBodyEnvTrueOverridesFile(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "c.json")
	if err := os.WriteFile(fp, []byte(`{"api_key":"k","features":{"gzip_chat_body":false}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WB2A_GZIP_CHAT_BODY", "true")
	c, err := Load(fp)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !c.Features.GzipChatBody {
		t.Fatal("WB2A_GZIP_CHAT_BODY=true 应覆盖文件里的 false")
	}
}

// 非法 env 值不改变已有配置（ParseBool 失败时保持文件/默认值）。
func TestGzipChatBodyEnvInvalidKeepsValue(t *testing.T) {
	t.Setenv("WB2A_GZIP_CHAT_BODY", "not-a-bool")
	c, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !c.Features.GzipChatBody {
		t.Fatal("非法 env 值应保持默认 true，而不是静默关闭")
	}
}
