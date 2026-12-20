// restart_required_test.go 钉住「保存配置后哪些字段真的需要重启」的口径。
//
// 缘起（2026-10-22 立账，2026-11-14 修）：restartRequiredFields 此前只看**新配置**、
// 把启动期字段无条件全列 ⇒ 改 api_key / pool / global 这类热生效字段也会返回一长串
// "需重启"，用户要么被误导去重启，要么对真正需要重启的项失去敏感度。现在按
// 归一化后的新旧**生效值**逐项比较，本文件同时钉住两个方向：
//   - 热生效字段不得出现在列表里（过度提示）；
//   - 启动期字段改了必须在列表里（漏提示比过度提示更危险：静默不生效）。
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"workbuddy2api/internal/livecfg"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/scheduler"
	"workbuddy2api/internal/upstream"
)

func mustParseConfig(t *testing.T, raw string) *Config {
	t.Helper()
	c, err := ParseConfig([]byte(raw))
	if err != nil {
		t.Fatalf("ParseConfig(%s): %v", raw, err)
	}
	return c
}

// TestRestartRequiredEmptyWhenUnchanged：同一份配置原样保存，不需要重启。
func TestRestartRequiredEmptyWhenUnchanged(t *testing.T) {
	const raw = `{"listen":"127.0.0.1:17963","hidden_models":["glm-4.6"],"server":{"read_timeout":"300s"}}`
	got := restartRequiredFields(mustParseConfig(t, raw), mustParseConfig(t, raw))
	if len(got) != 0 {
		t.Fatalf("配置未变，restart_required 应为空，实得 %v", got)
	}
}

// TestRestartRequiredIgnoresHotFields：热生效字段改了不得出现在列表里。
func TestRestartRequiredIgnoresHotFields(t *testing.T) {
	oldCfg := mustParseConfig(t, `{}`)
	newCfg := mustParseConfig(t, `{
		"api_key": "sk-new",
		"api_key_previous": "sk-old",
		"enterprise_gate": true,
		"cooldown": {"soft_rate": "120s", "soft_rate_max": "1h"},
		"features": {"sanitize_blacklist_fingerprints": false, "tool_call_meta_repeat": true},
		"global": {"chat_base": "https://example.com", "billing_base": "https://billing.example.com"},
		"pool": {
			"max_in_flight": 5, "breaker_threshold": 5, "credit_floor": 100,
			"chunk_quota_credits": 60, "idle_weight_per_hour": 1.0, "idle_weight_max": 6.0
		},
		"schedule": {
			"checkin_hours": [3, 15], "checkin_enabled": false,
			"balance_refresh_minutes": 10, "include_disabled_in_tasks": true
		}
	}`)
	got := restartRequiredFields(oldCfg, newCfg)
	if len(got) != 0 {
		t.Fatalf("热生效字段被误报为需重启：%v", got)
	}
}

// TestRestartRequiredDetectsStartupFields：每个启动期字段单独变化，必须单独报出。
func TestRestartRequiredDetectsStartupFields(t *testing.T) {
	cases := []struct{ name, newJSON string }{
		{"listen", `{"listen":"127.0.0.1:17963"}`},
		{"auth_dir", `{"auth_dir":"./auths2"}`},
		{"state_file", `{"state_file":"./data/state2.json"}`},
		// header 显式钉成旧默认 120，避免 timeout 变化顺带改变 header 的回落值。
		{"upstream.timeout_seconds", `{"upstream":{"timeout_seconds":600,"header_timeout_seconds":120}}`},
		{"upstream.dial_timeout_seconds", `{"upstream":{"dial_timeout_seconds":25}}`},
		{"upstream.header_timeout_seconds", `{"upstream":{"header_timeout_seconds":200}}`},
		{"upstream.idle_timeout_seconds", `{"upstream":{"idle_timeout_seconds":600}}`},
		{"upstream.user_agent", `{"upstream":{"user_agent":"WorkBuddy/5.5.5"}}`},
		{"upstream.client_version", `{"upstream":{"client_version":"5.5.5"}}`},
		{"upstream.cli_version", `{"upstream":{"cli_version":"2.0.0"}}`},
		{"upstream.device_token", `{"upstream":{"device_token":"dt-1"}}`},
		{"upstream.device_token_file", `{"upstream":{"device_token_file":"./dt.txt"}}`},
		{"upstream.client_name", `{"upstream":{"client_name":"WorkBuddy"}}`},
		{"upstream.identity", `{"upstream":{"identity":"cli"}}`},
		{"upstream.private_data", `{"upstream":{"private_data":"true"}}`},
		{"upstream.passthrough_ip", `{"upstream":{"passthrough_ip":true}}`},
		{"upstream.proxy_url", `{"upstream":{"proxy_url":"http://127.0.0.1:7890"}}`},
		{"ui.tray", `{"ui":{"tray":false}}`},
		{"upstash", `{"upstash":{"url":"rediss://default:tok@example.upstash.io:6379"}}`},
		{"session_sticky.enabled", `{"session_sticky":{"enabled":false}}`},
		{"session_sticky.ttl", `{"session_sticky":{"ttl":"45m"}}`},
		{"session_sticky.gc_interval", `{"session_sticky":{"gc_interval":"10m"}}`},
		{"pool.restricted_rotate_max", `{"pool":{"restricted_rotate_max":1}}`},
		{"pool.revoked_rotate_max", `{"pool":{"revoked_rotate_max":1}}`},
		{"pool.restriction_ttl", `{"pool":{"restriction_ttl":"2h"}}`},
		// pause 缺省跟随 window：显式钉住旧值 15m，避免 window 变化把 pause 一起带变。
		{"pool.restriction_wave_window", `{"pool":{"restriction_wave_window":"30m","restriction_pause":"15m"}}`},
		{"pool.restriction_wave_min", `{"pool":{"restriction_wave_min":3}}`},
		{"pool.restriction_pause", `{"pool":{"restriction_pause":"20m"}}`},
		{"schedule.resource_sync_enabled", `{"schedule":{"resource_sync_enabled":false}}`},
		{"schedule.activity_report_count", `{"schedule":{"activity_report_count":3}}`},
		{"global.enabled", `{"global":{"enabled":false}}`},
		{"server.read_timeout", `{"server":{"read_timeout":"120s"}}`},
		{"server.max_body_mb", `{"server":{"max_body_mb":16}}`},
		{"hidden_models", `{"hidden_models":["glm-4.6"]}`},
		{"prompt.mode", `{"prompt":{"mode":"passthrough"}}`},
		{"reqlog.enabled", `{"reqlog":{"enabled":true}}`},
		{"reqlog.dir", `{"reqlog":{"dir":"./logs"}}`},
		{"reqlog.retain_days", `{"reqlog":{"retain_days":3}}`},
		{"reqlog.max_mb", `{"reqlog":{"max_mb":10}}`},
		{"diagnostics.outbound_dump_dir", `{"diagnostics":{"outbound_dump_dir":"./dump"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oldCfg := mustParseConfig(t, `{}`)
			newCfg := mustParseConfig(t, tc.newJSON)
			got := restartRequiredFields(oldCfg, newCfg)
			if len(got) != 1 || got[0] != tc.name {
				t.Fatalf("只改 %s ⇒ 应只报它，实得 %v", tc.name, got)
			}
		})
	}
}

// TestRestartRequiredDetectsPromptFile：prompt.file 非空时 ParseConfig 会真的读文件，
// 用临时文件钉「改了要重启」。
func TestRestartRequiredDetectsPromptFile(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "prompt.md")
	if err := os.WriteFile(fp, []byte("system prompt"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldCfg := mustParseConfig(t, `{}`)
	newCfg := mustParseConfig(t, fmt.Sprintf(`{"prompt":{"file":%q}}`, filepath.ToSlash(fp)))
	got := restartRequiredFields(oldCfg, newCfg)
	if len(got) != 1 || got[0] != "prompt.file" {
		t.Fatalf("只改 prompt.file ⇒ 应只报它，实得 %v", got)
	}
}

// TestRestartRequiredEquivalentValues：语义相同、写法不同的值不算变化。
func TestRestartRequiredEquivalentValues(t *testing.T) {
	oldCfg := mustParseConfig(t, `{
		"session_sticky": {"ttl": "30m"},
		"server": {"read_timeout": "300s"},
		"hidden_models": ["cn:glm-4.6", "glm-4.6", " global:glm-5.0 "]
	}`)
	newCfg := mustParseConfig(t, `{
		"session_sticky": {"ttl": "1800s"},
		"server": {"read_timeout": "5m"},
		"hidden_models": ["glm-5.0", "glm-4.6"]
	}`)
	got := restartRequiredFields(oldCfg, newCfg)
	if len(got) != 0 {
		t.Fatalf("等价写法被误报为变化：%v", got)
	}
}

// TestRestartRequiredStableOrder：多个启动期字段同时变化时按表内固定顺序返回
// （面板按数组顺序展示，顺序稳定便于用户对照）。
func TestRestartRequiredStableOrder(t *testing.T) {
	oldCfg := mustParseConfig(t, `{}`)
	newCfg := mustParseConfig(t, `{
		"hidden_models": ["glm-4.6"],
		"listen": "127.0.0.1:17963",
		"ui": {"tray": false}
	}`)
	got := restartRequiredFields(oldCfg, newCfg)
	want := []string{"listen", "ui.tray", "hidden_models"}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}

// TestSaveConfigRestartRequiredIsRealDiff：端到端（读旧文件 → 合并 → 落盘 → 热应用）
// 只改热生效字段时返回空列表。
func TestSaveConfigRestartRequiredIsRealDiff(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "c.json")
	if err := os.WriteFile(fp, []byte(`{"api_key":"old-key","pool":{"max_in_flight":2}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	up := &upstream.Client{}
	p := pool.New("")
	sch := scheduler.New(scheduler.Config{})
	live := livecfg.New(livecfg.Snapshot{})

	got, err := saveConfig([]byte(`{"api_key":"new-key","pool":{"max_in_flight":3}}`), fp, live, p, up, sch)
	if err != nil {
		t.Fatalf("saveConfig: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("只改热生效字段，restart_required 应为空，实得 %v", got)
	}
}

// TestSaveConfigRestartRequiredReportsChangedStartupField：端到端改 hidden_models
// （handler 启动时构建 hidden 集合）必须报出来。
func TestSaveConfigRestartRequiredReportsChangedStartupField(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "c.json")
	if err := os.WriteFile(fp, []byte(`{"api_key":"k"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	up := &upstream.Client{}
	p := pool.New("")
	sch := scheduler.New(scheduler.Config{})
	live := livecfg.New(livecfg.Snapshot{})

	got, err := saveConfig([]byte(`{"hidden_models":["glm-4.6"]}`), fp, live, p, up, sch)
	if err != nil {
		t.Fatalf("saveConfig: %v", err)
	}
	if len(got) != 1 || got[0] != "hidden_models" {
		t.Fatalf("改 hidden_models ⇒ 应报它，实得 %v", got)
	}
}

// TestSaveConfigFallsBackWhenOldConfigUnparsable：旧文件坏掉时无法判定 diff，
// 保守返回全部启动项（宁可多提示，不可谎称已热生效）。
func TestSaveConfigFallsBackWhenOldConfigUnparsable(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "c.json")
	if err := os.WriteFile(fp, []byte(`{"api_key":`), 0o600); err != nil {
		t.Fatal(err)
	}
	up := &upstream.Client{}
	p := pool.New("")
	sch := scheduler.New(scheduler.Config{})
	live := livecfg.New(livecfg.Snapshot{})

	got, err := saveConfig([]byte(`{"api_key":"new-key"}`), fp, live, p, up, sch)
	if err != nil {
		t.Fatalf("saveConfig: %v", err)
	}
	want := allRestartFieldNames()
	if len(got) != len(want) {
		t.Fatalf("旧配置不可解析 ⇒ 应返回全量 %d 项，实得 %d 项：%v", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("回退列表顺序不一致：got %v want %v", got, want)
		}
	}
}
