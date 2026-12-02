package logfmt

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// 【回归，2026-11-28】Truncate 必须在 UTF-8 rune 边界回退。
//
// 旧实现在多个包各自裸写 s[:n]，把 3 字节汉字劈成半个；这些串会进错误回执（经
// encoding/json 变 U+FFFD）、面板（乱码）与日志（非法字节序列，grep 失效）。
// 用例对**每一个可能的 n** 断言：结果合法 UTF-8、不含 RuneError、不超上限——
// 只测一两个长度会漏掉"恰好劈在 4 字节 emoji 中间"这类边界。
func TestTruncateStaysOnRuneBoundary(t *testing.T) {
	samples := []struct {
		name string
		s    string
	}{
		{"纯中文", "上游错误：账号额度已用尽，将在明天九点重置"},
		{"中英混排", "error: 请求体不是合法 JSON; it starts with {\"model\""},
		{"4字节emoji", "🎉😀🚀😅🎯 emoji 串前后都有 ascii"},
		{"emoji与中文混排", "抽奖完成 🎲 第1抽 7 天补签卡"},
		{"纯ASCII", "plain ascii body, no multibyte rune at all"},
	}
	for _, tc := range samples {
		t.Run(tc.name, func(t *testing.T) {
			for n := 0; n <= len(tc.s)+2; n++ {
				got := Truncate(tc.s, n)
				if !utf8.ValidString(got) {
					t.Fatalf("n=%d: 截断结果不是合法 UTF-8：%q", n, got)
				}
				if strings.ContainsRune(got, utf8.RuneError) {
					t.Fatalf("n=%d: 截断结果含 U+FFFD（rune 被劈开）：%q", n, got)
				}
				if n <= 0 {
					if got != "" {
						t.Fatalf("n=%d: 应返回空串，实得 %q", n, got)
					}
					continue
				}
				if len(got) > n {
					t.Fatalf("n=%d: 结果超出字节上限（len=%d）：%q", n, len(got), got)
				}
			}
		})
	}
}

// 定点断言"整字符让出"：切点落在汉字/emoji 中间时该字符整体丢弃，而不是留半个。
func TestTruncateDropsWholeRune(t *testing.T) {
	tests := []struct {
		name string
		s    string
		n    int
		want string
	}{
		{"n=0 空串", "中文", 0, ""},
		{"负数空串", "中文", -3, ""},
		{"正好切在汉字边界", "中文字", 6, "中文"},
		{"切在汉字中间回退一字", "中文字", 4, "中"},
		{"切在汉字首字节前", "中文字", 3, "中"},
		{"ASCII 不受影响", "abcdef", 4, "abcd"},
		{"切在4字节emoji中间回退", "a😀b", 3, "a"},
		{"4字节emoji完整保留", "a😀b", 5, "a😀"},
		{"原文短于上限原样返回", "中文", 100, "中文"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Truncate(tc.s, tc.n); got != tc.want {
				t.Fatalf("Truncate(%q, %d) = %q, want %q", tc.s, tc.n, got, tc.want)
			}
		})
	}
}

// 首尾空白先剥离（与旧 upstream/ 内部实现口径一致），且剥离不能破坏 rune 边界。
func TestTruncateTrimsSpace(t *testing.T) {
	if got := Truncate("  中文错误  ", 100); got != "中文错误" {
		t.Fatalf("应剥离首尾空白，实得 %q", got)
	}
	got := Truncate("  中文字符  ", 4)
	if !utf8.ValidString(got) || strings.ContainsRune(got, utf8.RuneError) {
		t.Fatalf("剥离空白后截断产生了非法 UTF-8：%q", got)
	}
}
