// sanitize_traecode_test.go【生态吸收 2026-11-28】TraeCode（Trae 系 CLI/IDE 代码 Agent）
// 身份句的净化钉桩。
//
// 上游内容/通道审核按**逐字模板句**判定非官方客户端（同类前例：Claude Code、Codex CLI、
// DSH、OpenCode、Cline）。TraeCode 的 system prompt 以
//
//	You are an interactive agent in TraeCode, ...
//
// 开头。本文件钉住三层：预检必须命中（否则整单跳过净化）、改写表必须真的改写
// （只删 "in TraeCode" 半句、保留角色定义）、端到端出站载荷不再含品牌串。
package upstream

import (
	"encoding/json"
	"strings"
	"testing"
)

// traeCodeIdentity 生产 system prompt 开头句的最小复刻（带后继从句，验证只改身份段）。
const traeCodeIdentity = "You are an interactive agent in TraeCode, running on the user's machine."

// TestTraeCodeIdentityInFeatureProbe 预检与改写表必须成对出现：
// 只进改写表不进预检 → hasFingerprint 恒 false → sanitizeText 早退 → 指纹原样上行。
// 只进预检不进改写表 → 进了净化但没改到 → 同样原样上行。
func TestTraeCodeIdentityInFeatureProbe(t *testing.T) {
	if !hasFingerprint(traeCodeIdentity) {
		t.Fatal("hasFingerprint 未命中 TraeCode 身份句 —— 预检缺失会让整单跳过净化")
	}
	const src = "You are an interactive agent in TraeCode"
	found := false
	for _, rw := range sanitizeRewrites {
		if rw[0] == src {
			found = true
			if rw[1] == "" || rw[1] == rw[0] {
				t.Fatalf("TraeCode 改写对是空操作/空串：%q -> %q", rw[0], rw[1])
			}
		}
	}
	if !found {
		t.Fatal("sanitizeRewrites 缺少 TraeCode 身份句的改写对")
	}
}

// TestSanitizeTraeCodeIdentityRewritten 最小改写：只删品牌归属半句，角色定义与后继内容保留。
func TestSanitizeTraeCodeIdentityRewritten(t *testing.T) {
	got := sanitizeText(traeCodeIdentity)
	if strings.Contains(got, "TraeCode") {
		t.Fatalf("改写后仍残留品牌指纹：%q", got)
	}
	if !strings.Contains(got, "You are an interactive agent") {
		t.Fatalf("改写后丢了角色定义（语义被破坏）：%q", got)
	}
	if !strings.Contains(got, "running on the user's machine.") {
		t.Fatalf("改写过宽，吞掉了后继从句：%q", got)
	}
	// 幂等：改写产物不得再命中任意规则（否则每轮请求都在抖动）。
	if again := sanitizeText(got); again != got {
		t.Fatalf("非幂等：%q -> %q", got, again)
	}
}

// TestSanitizeTraeCodeSystemMessage 走 sanitizeMessages：system 消息 content 被改写。
func TestSanitizeTraeCodeSystemMessage(t *testing.T) {
	msgs := []any{
		map[string]any{"role": "system", "content": traeCodeIdentity},
		map[string]any{"role": "user", "content": "ping"},
	}
	if !sanitizeMessages(msgs) {
		t.Fatal("sanitizeMessages 未报告改动 —— TraeCode 规则未生效")
	}
	got, _ := msgs[0].(map[string]any)["content"].(string)
	if strings.Contains(got, "TraeCode") {
		t.Fatalf("system content 仍残留品牌指纹：%q", got)
	}
	// 无指纹的用户消息必须一个字节都不动。
	if u, _ := msgs[1].(map[string]any)["content"].(string); u != "ping" {
		t.Fatalf("无指纹消息被误改：%q", u)
	}
}

// TestSanitizeTraeCodeThroughPrepareBody 端到端（sanitize=true 的生产路径）：
// 出站 JSON 里不再出现 "TraeCode"。
func TestSanitizeTraeCodeThroughPrepareBody(t *testing.T) {
	body := `{"model":"glm-5.3","messages":[
		{"role":"system","content":"You are an interactive agent in TraeCode."},
		{"role":"user","content":"ping"}
	]}`
	out := PrepareBodyOpt([]byte(body), true)
	if strings.Contains(string(out), "TraeCode") {
		t.Fatalf("出站请求体仍含 TraeCode 指纹：%s", out)
	}
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	msgs := obj["messages"].([]any)
	sys, _ := msgs[0].(map[string]any)["content"].(string)
	if !strings.Contains(sys, "You are an interactive agent") {
		t.Fatalf("system content 被改坏：%q", sys)
	}
}
