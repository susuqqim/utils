package reqlog

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// 【回归，2026-11-28】SanitizeIP 的"非 IP 回落截断"分支按 rune 边界切。
// 该字段客户端可控（X-Forwarded-For 等可填任意串），裸 s[:64] 会在归档 NDJSON
// 里留下半个汉字——非法 UTF-8，grep 与面板展示都会出乱码。
func TestSanitizeIPNonIPUTF8Safe(t *testing.T) {
	s := strings.Repeat("中文主机名", 40) // 300 字节，无 ':' 与 '.'，走回落截断
	got := SanitizeIP(s)
	if !utf8.ValidString(got) {
		t.Fatalf("结果不是合法 UTF-8：%q", got)
	}
	if strings.ContainsRune(got, utf8.RuneError) {
		t.Fatalf("结果含 U+FFFD（rune 被劈开）：%q", got)
	}
	if len(got) > 64 {
		t.Fatalf("超出 64 字节上限：len=%d", len(got))
	}
	// 正常 IP 的 /24、/48 口径不受影响。
	if got := SanitizeIP("1.2.3.4"); got != "1.2.3.0/24" {
		t.Fatalf("IPv4 口径回归：%q", got)
	}
}
