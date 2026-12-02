package panel

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// 【回归，2026-11-28】truncateStr 裁的是**上游错误回执**（多为中文），必须按 rune 边界切。
//
// 裸 s[:n] 会把 3 字节汉字劈成半个，经 encoding/json 透给面板就变 U+FFFD 乱码——
// 面板上那句报错反而认不出是哪条上游文案。
func TestTruncateStrUTF8Safe(t *testing.T) {
	samples := []string{
		"上游错误：账号额度已用尽，将在明天九点重置，请稍后重试",
		"error: 该后端无此模型 (11102) 🚫 请改用 global: 前缀",
		"🎲 第1抽 7 天补签卡 😀😀😀",
	}
	for _, s := range samples {
		for n := 0; n <= len(s)+2; n++ {
			got := truncateStr(s, n)
			if !utf8.ValidString(got) {
				t.Fatalf("n=%d: 结果不是合法 UTF-8：%q", n, got)
			}
			if strings.ContainsRune(got, utf8.RuneError) {
				t.Fatalf("n=%d: 结果含 U+FFFD（rune 被劈开）：%q", n, got)
			}
		}
	}
}

// 短于上限原样返回（不加省略号）；超限时保留上限内整字符并补 "…"。
func TestTruncateStrSuffixAndBound(t *testing.T) {
	if got := truncateStr("短错误", 100); got != "短错误" {
		t.Fatalf("短文本应原样返回，实得 %q", got)
	}
	long := strings.Repeat("中文", 100) // 600 字节
	got := truncateStr(long, 160)
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("截断后应补省略号，实得 %q", got)
	}
	if body := strings.TrimSuffix(got, "…"); len(body) > 160 {
		t.Fatalf("截断主体超出 160 字节上限：len=%d", len(body))
	}
	if !utf8.ValidString(got) {
		t.Fatalf("截断结果不是合法 UTF-8：%q", got)
	}
}
