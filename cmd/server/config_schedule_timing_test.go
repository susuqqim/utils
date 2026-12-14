// config_schedule_timing_test.go 钉住 plan:qa-r1-sched-panel 的 P0-3：
// 4 个新排程时长字段（keepalive_renew_before / task_slot_jitter / task_account_delay /
// task_account_jitter）的默认值、"0" 显式关闭（不被默认回填覆盖）、非法/超限值拒绝、
// config.example.json 可解析，以及面板保存配置时 SetTaskTiming 的同步。
package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/livecfg"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/scheduler"
	"workbuddy2api/internal/upstream"
)

func TestScheduleTimingDefaults(t *testing.T) {
	c := Default()
	if err := c.normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	cases := []struct {
		name string
		got  time.Duration
		str  string
		want time.Duration
	}{
		{"keepalive_renew_before", c.Schedule.KeepaliveRenewBeforeD, c.Schedule.KeepaliveRenewBefore, 168 * time.Hour},
		{"task_slot_jitter", c.Schedule.TaskSlotJitterD, c.Schedule.TaskSlotJitter, 5 * time.Minute},
		{"task_account_delay", c.Schedule.TaskAccountDelayD, c.Schedule.TaskAccountDelay, 2 * time.Second},
		{"task_account_jitter", c.Schedule.TaskAccountJitterD, c.Schedule.TaskAccountJitter, 3 * time.Second},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s=%v want %v（默认值）", tc.name, tc.got, tc.want)
		}
		if strings.TrimSpace(tc.str) == "" {
			t.Errorf("%s 回显字符串为空（面板配置页无法展示默认值）", tc.name)
		}
	}
}

// TestScheduleTimingExplicitZeroDisables "0"/"0s" 必须保留为「显式关闭」，
// 绝不能被默认值回填覆盖（否则用户以为关掉了抖动，实际仍在 sleep/抖动）。
func TestScheduleTimingExplicitZeroDisables(t *testing.T) {
	raw := `{"schedule":{"keepalive_renew_before":"0","task_slot_jitter":"0s","task_account_delay":"0","task_account_jitter":"0s"}}`
	c, err := ParseConfig([]byte(raw))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if c.Schedule.KeepaliveRenewBeforeD != 0 {
		t.Errorf("keepalive_renew_before=0 被覆盖为 %v", c.Schedule.KeepaliveRenewBeforeD)
	}
	if c.Schedule.TaskSlotJitterD != 0 {
		t.Errorf("task_slot_jitter=0 被覆盖为 %v", c.Schedule.TaskSlotJitterD)
	}
	if c.Schedule.TaskAccountDelayD != 0 {
		t.Errorf("task_account_delay=0 被覆盖为 %v", c.Schedule.TaskAccountDelayD)
	}
	if c.Schedule.TaskAccountJitterD != 0 {
		t.Errorf("task_account_jitter=0 被覆盖为 %v", c.Schedule.TaskAccountJitterD)
	}
}

// TestScheduleTimingEmptyFallsBackToDefaults 空串/空白 = 未配置 → 回落默认值。
func TestScheduleTimingEmptyFallsBackToDefaults(t *testing.T) {
	raw := `{"schedule":{"keepalive_renew_before":"","task_slot_jitter":" ","task_account_delay":"","task_account_jitter":"\t"}}`
	c, err := ParseConfig([]byte(raw))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if c.Schedule.KeepaliveRenewBeforeD != 168*time.Hour {
		t.Errorf("空串应回落 168h，got %v", c.Schedule.KeepaliveRenewBeforeD)
	}
	if c.Schedule.TaskSlotJitterD != 5*time.Minute {
		t.Errorf("空白应回落 5m，got %v", c.Schedule.TaskSlotJitterD)
	}
	if c.Schedule.TaskAccountDelayD != 2*time.Second {
		t.Errorf("空串应回落 2s，got %v", c.Schedule.TaskAccountDelayD)
	}
	if c.Schedule.TaskAccountJitterD != 3*time.Second {
		t.Errorf("空白应回落 3s，got %v", c.Schedule.TaskAccountJitterD)
	}
}

// TestScheduleTimingParsedValues 合法值原样解析（含 keepalive 窗口无上限）。
func TestScheduleTimingParsedValues(t *testing.T) {
	raw := `{"schedule":{"keepalive_renew_before":"720h","task_slot_jitter":"90s","task_account_delay":"1500ms","task_account_jitter":"10s"}}`
	c, err := ParseConfig([]byte(raw))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if c.Schedule.KeepaliveRenewBeforeD != 720*time.Hour {
		t.Errorf("keepalive_renew_before=%v want 720h", c.Schedule.KeepaliveRenewBeforeD)
	}
	if c.Schedule.TaskSlotJitterD != 90*time.Second {
		t.Errorf("task_slot_jitter=%v want 90s", c.Schedule.TaskSlotJitterD)
	}
	if c.Schedule.TaskAccountDelayD != 1500*time.Millisecond {
		t.Errorf("task_account_delay=%v want 1.5s", c.Schedule.TaskAccountDelayD)
	}
	if c.Schedule.TaskAccountJitterD != 10*time.Second {
		t.Errorf("task_account_jitter=%v want 10s", c.Schedule.TaskAccountJitterD)
	}
}

// TestScheduleTimingRejectsInvalid 非法/负值/超限 → fail fast（不能静默吞掉，
// 否则用户以为生效、实际排程按旧值跑）。
func TestScheduleTimingRejectsInvalid(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string // 期望的错误片段（定位字段）
	}{
		{"keepalive_not_duration", `{"schedule":{"keepalive_renew_before":"soon"}}`, "keepalive_renew_before"},
		{"keepalive_negative", `{"schedule":{"keepalive_renew_before":"-1h"}}`, "keepalive_renew_before"},
		{"slot_jitter_negative", `{"schedule":{"task_slot_jitter":"-5m"}}`, "task_slot_jitter"},
		{"slot_jitter_over_limit", `{"schedule":{"task_slot_jitter":"56m"}}`, "task_slot_jitter"},
		{"account_delay_over_limit", `{"schedule":{"task_account_delay":"61s"}}`, "task_account_delay"},
		{"account_delay_not_duration", `{"schedule":{"task_account_delay":"2 seconds"}}`, "task_account_delay"},
		{"account_jitter_negative", `{"schedule":{"task_account_jitter":"-1s"}}`, "task_account_jitter"},
		{"account_jitter_over_limit", `{"schedule":{"task_account_jitter":"2m"}}`, "task_account_jitter"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseConfig([]byte(tc.raw)); err == nil {
				t.Fatalf("应拒绝非法时长: %s", tc.raw)
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("错误信息应点名字段 %q: %v", tc.want, err)
			}
		})
	}
}

// TestConfigExampleJSONScheduleTiming config.example.json 必须合法且写明这 4 个键。
func TestConfigExampleJSONScheduleTiming(t *testing.T) {
	raw, err := os.ReadFile("../../config.example.json")
	if err != nil {
		t.Fatal(err)
	}
	c, err := ParseConfig(raw)
	if err != nil {
		t.Fatalf("config.example.json 解析失败: %v", err)
	}
	if c.Schedule.KeepaliveRenewBeforeD != 168*time.Hour {
		t.Errorf("example keepalive_renew_before=%v want 168h", c.Schedule.KeepaliveRenewBeforeD)
	}
	if c.Schedule.TaskSlotJitterD != 5*time.Minute {
		t.Errorf("example task_slot_jitter=%v want 5m", c.Schedule.TaskSlotJitterD)
	}
	if c.Schedule.TaskAccountDelayD != 2*time.Second {
		t.Errorf("example task_account_delay=%v want 2s", c.Schedule.TaskAccountDelayD)
	}
	if c.Schedule.TaskAccountJitterD != 3*time.Second {
		t.Errorf("example task_account_jitter=%v want 3s", c.Schedule.TaskAccountJitterD)
	}

	// 键名拼写守卫（字段名写错时 ParseConfig 仍会成功，只是用默认值 —— 极易漏）。
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("非法 JSON: %v", err)
	}
	sched, _ := m["schedule"].(map[string]any)
	for _, k := range []string{"keepalive_renew_before", "task_slot_jitter", "task_account_delay", "task_account_jitter"} {
		if _, ok := sched[k]; !ok {
			t.Errorf("config.example.json 缺少 schedule.%s", k)
		}
	}
}

// TestSaveConfigHotAppliesTaskTiming 面板保存配置必须把新排程时长同步到运行中的
// 调度器（SetTaskTiming），否则用户改了提前续期窗口/抖动后要重启才生效。
//
// 观测方式：scheduler 的时长读取器未导出，故用**行为**验——把 renew_before 设成 48h 后，
// 30 天后过期（窗口外）的号不得打 /token/refresh，而 1 小时后过期（窗口内）的号必须刷新。
// 若 SetTaskTiming 漏接线（renewBefore 仍为 New() 的零值 0），两个号都会刷新。
func TestSaveConfigHotAppliesTaskTiming(t *testing.T) {
	var refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/token/refresh") {
			refreshCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"data":{"accessToken":"at-new","refreshToken":"rt-new","expiresIn":3600}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	base, err := json.MarshalIndent(Default(), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, base, 0o600); err != nil {
		t.Fatal(err)
	}

	p := pool.New("")
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	now := time.Now().Unix()
	p.Add(&auth.Auth{UID: "far", AccessToken: "at", RefreshToken: "rt", ExpiresAt: now + 30*24*3600})
	p.Add(&auth.Auth{UID: "near", AccessToken: "at", RefreshToken: "rt", ExpiresAt: now + 3600})
	sch := scheduler.New(scheduler.Config{Pool: p, Upstream: up})
	live := livecfg.New(livecfg.Snapshot{})

	incoming, err := json.Marshal(map[string]any{
		"schedule": map[string]any{
			"keepalive_renew_before": "48h",
			"task_slot_jitter":       "0",
			"task_account_delay":     "750ms",
			"task_account_jitter":    "0",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	restart, err := saveConfig(incoming, path, live, p, up, sch)
	if err != nil {
		t.Fatalf("saveConfig: %v", err)
	}
	for _, name := range restart {
		if strings.HasPrefix(name, "schedule.task_") || name == "schedule.keepalive_renew_before" {
			t.Errorf("%s 已热生效，不应出现在 restart_required: %v", name, restart)
		}
	}
	// 落盘后的配置文件必须保留新键（面板回显/下次启动同口径）。
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	c, err := ParseConfig(saved)
	if err != nil {
		t.Fatalf("落盘配置不可解析: %v", err)
	}
	if c.Schedule.KeepaliveRenewBeforeD != 48*time.Hour {
		t.Errorf("落盘 keepalive_renew_before=%v want 48h", c.Schedule.KeepaliveRenewBeforeD)
	}
	if c.Schedule.TaskSlotJitterD != 0 {
		t.Errorf("落盘 task_slot_jitter=%v want 0（显式关闭）", c.Schedule.TaskSlotJitterD)
	}
	if c.Schedule.TaskAccountDelayD != 750*time.Millisecond {
		t.Errorf("落盘 task_account_delay=%v want 750ms", c.Schedule.TaskAccountDelayD)
	}

	// 热生效行为验：只有临期号（1h）落在 48h 窗口内。
	sch.RunKeepaliveNow()
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("SetTaskTiming 未热生效：refresh calls=%d want 1（只有临期号应刷新）", got)
	}
	if a := p.AuthByUID("near"); a == nil || a.AccessTokenValue() != "at-new" {
		t.Errorf("临期号应已被刷新: %+v", a)
	}
	if a := p.AuthByUID("far"); a == nil || a.AccessTokenValue() != "at" {
		t.Errorf("窗口外的远期号不应被刷新: %+v", a)
	}
}
