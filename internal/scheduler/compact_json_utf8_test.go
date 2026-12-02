package scheduler

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

// 【回归，2026-11-28】compactJSON 裁的是上游奖品载荷（含中文奖品名），必须按 rune 边界切。
// 裸 s[:220] 会在日志里留下半个汉字——非法 UTF-8，grep 与面板展示都会出乱码。
func TestCompactJSONUTF8Safe(t *testing.T) {
	// 构造 >220 字节的中文 JSON（奖品名中文 + emoji）。
	raw := json.RawMessage(`{"prize":{"name":"7 天补签卡 🎲 连登奖励","desc":"` + strings.Repeat("中文奖品说明", 20) + `"}}`)
	if len(raw) <= 220 {
		t.Fatalf("用例载荷应超过 220 字节，实得 %d", len(raw))
	}
	got := compactJSON(raw)
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("超限载荷截断后应补省略号，实得 %q", got)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("截断结果不是合法 UTF-8：%q", got)
	}
	if strings.ContainsRune(got, utf8.RuneError) {
		t.Fatalf("截断结果含 U+FFFD（rune 被劈开）：%q", got)
	}
	if body := strings.TrimSuffix(got, "…"); len(body) > 220 {
		t.Fatalf("截断主体超出 220 字节上限：len=%d", len(body))
	}
	// 短载荷原样返回、不补省略号。
	if short := compactJSON(json.RawMessage(`{"ok":true}`)); short != `{"ok":true}` {
		t.Fatalf("短载荷应原样返回，实得 %q", short)
	}
}
