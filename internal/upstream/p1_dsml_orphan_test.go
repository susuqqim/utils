// p1_dsml_orphan_test.go QA 回归（P1-2）：
//   - 块外孤立 DSML 闭合标签（双竖线 / 单竖线，invoke / calls / parameter）逐段剥离；
//   - 跨 chunk 分片暂存，未闭合的半截前缀 Flush 原样回吐（绝不吞字节）；
//   - 有可见正文或 tool_calls 时静默剥离并正常收尾；
//   - 纯孤立闭合标签（无正文无 tool_calls）：流式抑制 finish_reason:stop 改发 SSE error 帧
//     并返回 ErrEmptyDSMLReply；非流式 RepairAggregatedResponseEx 返回 ErrEmptyDSMLReply。
package upstream

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

// singlePipeClose 拼单全角竖线变体的 DSML 闭合标签：</｜DSML｜ kw>。
func singlePipeClose(kw string) string {
	return "</\uFF5C" + "DSML" + "\uFF5C" + " " + kw + ">"
}

func TestMarkupOrphanCloseAllVariantsStripped(t *testing.T) {
	tags := []struct {
		name string
		tag  string
	}{
		{"double_invoke", markupInvokeClose},
		{"double_calls", markupClose},
		{"double_parameter", markupParamClose},
		{"single_invoke", singlePipeClose("invoke")},
		{"single_calls", singlePipeClose("calls")},
		{"single_parameter", singlePipeClose("parameter")},
		{"double_extra_space", "</\uFF5C\uFF5CDSML\uFF5C\uFF5C  invoke \t>"},
	}
	for _, tc := range tags {
		t.Run(tc.name, func(t *testing.T) {
			r := NewMarkupRepair(testTools, false)
			input := "前" + tc.tag + "后"
			out, calls := feedAll(r, []string{input})
			if out != "前后" {
				t.Fatalf("孤立闭合标签必须剥离\n得到: %q\n期望: %q", out, "前后")
			}
			if len(calls) != 0 {
				t.Fatalf("孤立闭合标签不得产出 tool_calls: %+v", calls)
			}
			if got := r.OrphanClose(); got != 1 {
				t.Fatalf("OrphanClose()=%d want 1", got)
			}
			if got := r.Orphan(); got != 0 {
				t.Fatalf("Orphan()=%d want 0（闭合标签不计裸 invoke 头）", got)
			}
		})
	}
}

func TestMarkupOrphanCloseAcrossChunkBoundaries(t *testing.T) {
	tags := []string{
		markupInvokeClose,
		markupParamClose,
		singlePipeClose("invoke"),
		singlePipeClose("calls"),
	}
	for _, tag := range tags {
		for cut := 1; cut < len(tag); cut++ {
			r := NewMarkupRepair(testTools, false)
			chunks := []string{"前" + tag[:cut], tag[cut:] + "后"}
			out, calls := feedAll(r, chunks)
			if out != "前后" {
				t.Fatalf("tag=%q cut=%d 跨分片剥离错误\n得到: %q\n期望: %q", tag, cut, out, "前后")
			}
			if len(calls) != 0 {
				t.Fatalf("tag=%q cut=%d 不得产出 tool_calls", tag, cut)
			}
			if got := r.OrphanClose(); got != 1 {
				t.Fatalf("tag=%q cut=%d OrphanClose()=%d want 1", tag, cut, got)
			}
		}
	}
}

// 半截非闭合标签（合法前缀）在 Feed 里暂存、Flush 原样回吐，不计数不吞字节。
func TestMarkupOrphanClosePartialPrefixFlushedVerbatim(t *testing.T) {
	partials := []string{
		"</",
		"</\uFF5C",
		"</\uFF5CDS",
		"</\uFF5CDSML",
		"</\uFF5CDSML\uFF5C",
		"</\uFF5CDSML\uFF5C inv",
		"</\uFF5CDSML\uFF5C invoke",
	}
	for _, tail := range partials {
		r := NewMarkupRepair(testTools, false)
		in := "x" + tail
		emit, calls := r.Feed(in)
		if emit != "x" {
			t.Fatalf("partial=%q 应只先透出前缀正文，实得 %q", tail, emit)
		}
		if len(calls) != 0 {
			t.Fatalf("partial=%q 不得产出 tool_calls", tail)
		}
		if got := r.OrphanClose(); got != 0 {
			t.Fatalf("partial=%q 不得计入 OrphanClose，实得 %d", tail, got)
		}
		flushed := r.Flush()
		if flushed != tail {
			t.Fatalf("partial=%q Flush 必须原样回吐\n得到: %q\n期望: %q", tail, flushed, tail)
		}
		if emit+flushed != in {
			t.Fatalf("partial=%q 字节丢失: in=%q out=%q", tail, in, emit+flushed)
		}
	}
}

func TestRepairAggregatedResponseExOrphanSemantics(t *testing.T) {
	t.Run("pure_orphan_returns_ErrEmptyDSMLReply", func(t *testing.T) {
		content := markupParamClose + singlePipeClose("invoke") + "\n"
		msg := map[string]any{"role": "assistant", "content": content}
		resp := map[string]any{
			"choices": []any{
				map[string]any{"message": msg, "finish_reason": "stop"},
			},
		}
		r, err := RepairAggregatedResponseEx(resp, testTools, false)
		if !errors.Is(err, ErrEmptyDSMLReply) {
			t.Fatalf("err=%v want ErrEmptyDSMLReply", err)
		}
		if r.OrphanClose() != 2 {
			t.Fatalf("OrphanClose()=%d want 2", r.OrphanClose())
		}
		got, _ := msg["content"].(string)
		if strings.TrimSpace(got) != "" || strings.Contains(got, "DSML") || strings.Contains(got, "\uFF5C") {
			t.Fatalf("孤立闭合标签应被剥离，实得 content=%q", got)
		}
	})

	t.Run("visible_content_stripped_and_normal", func(t *testing.T) {
		msg := map[string]any{"role": "assistant", "content": "你好" + markupInvokeClose + "世界"}
		resp := map[string]any{
			"choices": []any{
				map[string]any{"message": msg, "finish_reason": "stop"},
			},
		}
		r, err := RepairAggregatedResponseEx(resp, testTools, false)
		if err != nil {
			t.Fatalf("有可见正文时应静默剥离正常结束，实得 err=%v", err)
		}
		if got := msg["content"]; got != "你好世界" {
			t.Fatalf("content=%q want 你好世界", got)
		}
		if r.OrphanClose() != 1 {
			t.Fatalf("OrphanClose()=%d want 1", r.OrphanClose())
		}
	})

	t.Run("tool_calls_present_normal", func(t *testing.T) {
		content := singlePipeClose("calls") + "\n" + mkBlock(mkInvoke("exec_command", mkParam("cmd", "ls")))
		msg := map[string]any{"role": "assistant", "content": content}
		resp := map[string]any{
			"choices": []any{
				map[string]any{"message": msg, "finish_reason": "stop"},
			},
		}
		r, err := RepairAggregatedResponseEx(resp, testTools, false)
		if err != nil {
			t.Fatalf("含可还原工具调用时应正常结束，实得 err=%v", err)
		}
		if r.Converted() != 1 || r.OrphanClose() != 1 {
			t.Fatalf("Converted=%d OrphanClose=%d want 1/1", r.Converted(), r.OrphanClose())
		}
		tcs, _ := msg["tool_calls"].([]any)
		if len(tcs) != 1 {
			t.Fatalf("tool_calls=%#v want 1", msg["tool_calls"])
		}
		choice := resp["choices"].([]any)[0].(map[string]any)
		if choice["finish_reason"] != "tool_calls" {
			t.Fatalf("finish_reason=%v want tool_calls", choice["finish_reason"])
		}
		if got, _ := msg["content"].(string); strings.TrimSpace(got) != "" {
			t.Fatalf("content 应为空，实得 %q", got)
		}
	})

	t.Run("preexisting_tool_calls_still_strip_orphan", func(t *testing.T) {
		// 已带结构化 tool_calls（上游已解析）且 finish_reason=tool_calls：
		// 块外孤立闭合标签仍应静默剥离，且不得覆盖/改写既有 tool_calls。
		msg := map[string]any{
			"role":    "assistant",
			"content": "说明" + markupInvokeClose + markupParamClose,
			"tool_calls": []any{map[string]any{
				"id": "call_existing", "type": "function",
				"function": map[string]any{"name": "exec_command", "arguments": `{"cmd":"ls"}`},
			}},
		}
		resp := map[string]any{
			"choices": []any{
				map[string]any{"message": msg, "finish_reason": "tool_calls"},
			},
		}
		r, err := RepairAggregatedResponseEx(resp, testTools, false)
		if err != nil {
			t.Fatalf("含既有 tool_calls 时应正常结束，实得 err=%v", err)
		}
		if r == nil {
			t.Fatal("nil repair")
		}
		got, _ := msg["content"].(string)
		if strings.Contains(got, "DSML") || strings.Contains(got, "\uFF5C") {
			t.Fatalf("既有 tool_calls 时块外孤立闭合标签必须剥离，实得 content=%q", got)
		}
		if got != "说明" {
			t.Fatalf("content=%q want 说明", got)
		}
		tcs, _ := msg["tool_calls"].([]any)
		if len(tcs) != 1 {
			t.Fatalf("既有 tool_calls 不得丢失: %#v", msg["tool_calls"])
		}
	})
}

func TestStreamOrphanCloseVisibleContentNormalFinish(t *testing.T) {
	raw := markupRunStream(
		markupChunk(map[string]any{"role": "assistant"}, ""),
		markupChunk(map[string]any{"content": "你好" + singlePipeClose("invoke")}, ""),
		markupChunk(map[string]any{"content": "世界"}, ""),
		markupChunk(map[string]any{}, "stop"),
	)
	rec := httptest.NewRecorder()
	err := StreamContextOpt(context.Background(), rec, strings.NewReader(raw), false,
		WithMarkupRepair(NewMarkupRepair(testTools, false)))
	if err != nil {
		t.Fatalf("有正文时应正常结束，实得 err=%v", err)
	}
	body := rec.Body.String()
	p := markupScan(t, framesFromBody(t, body))
	if p.content.String() != "你好世界" {
		t.Fatalf("content=%q want 你好世界", p.content.String())
	}
	if len(p.finishAt) != 1 || p.finishValue[0] != "stop" {
		t.Fatalf("finish=%v @%v want 恰好一次 stop", p.finishValue, p.finishAt)
	}
	if strings.Contains(body, "DSML") || strings.Contains(body, "\uFF5C") {
		t.Fatalf("响应残留孤立闭合标签: %s", body)
	}
}

func TestStreamOrphanCloseWithToolCallsNormalFinish(t *testing.T) {
	raw := markupRunStream(
		markupChunk(map[string]any{"role": "assistant"}, ""),
		markupChunk(map[string]any{"content": markupInvokeClose}, ""),
		markupChunk(map[string]any{"tool_calls": []any{
			map[string]any{
				"index": float64(0), "id": "call_1", "type": "function",
				"function": map[string]any{"name": "exec_command", "arguments": "{}"},
			},
		}}, ""),
		markupChunk(map[string]any{}, "stop"),
	)
	rec := httptest.NewRecorder()
	err := StreamContextOpt(context.Background(), rec, strings.NewReader(raw), false,
		WithMarkupRepair(NewMarkupRepair(testTools, false)))
	if err != nil {
		t.Fatalf("含 tool_calls 时应正常结束，实得 err=%v", err)
	}
	body := rec.Body.String()
	p := markupScan(t, framesFromBody(t, body))
	if len(p.toolFrameAt) != 1 {
		t.Fatalf("tool_calls 帧数=%d want 1", len(p.toolFrameAt))
	}
	if len(p.finishAt) != 1 || p.finishValue[0] != "tool_calls" {
		t.Fatalf("finish=%v @%v want 恰好一次 tool_calls", p.finishValue, p.finishAt)
	}
	if strings.Contains(body, "\uFF5C") {
		t.Fatalf("孤立闭合标签未剥离: %s", body)
	}
}

func TestStreamPureOrphanCloseEmitsErrorFrame(t *testing.T) {
	raw := markupRunStream(
		markupChunk(map[string]any{"role": "assistant"}, ""),
		// 跨 chunk 切分单竖线孤立闭合标签：</｜ + DSML｜ invoke>
		markupChunk(map[string]any{"content": "</\uFF5C"}, ""),
		markupChunk(map[string]any{"content": "DSML\uFF5C invoke>"}, ""),
		markupChunk(map[string]any{}, "stop"),
	)
	rec := httptest.NewRecorder()
	err := StreamContextOpt(context.Background(), rec, strings.NewReader(raw), false,
		WithMarkupRepair(NewMarkupRepair(testTools, false)))
	if !errors.Is(err, ErrEmptyDSMLReply) {
		t.Fatalf("err=%v want ErrEmptyDSMLReply", err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, ErrEmptyDSMLReply.Error()) {
		t.Fatalf("缺少 SSE error 帧文案: %s", body)
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("缺少 [DONE]: %s", body)
	}
	if strings.Contains(body, `"finish_reason":"stop"`) {
		t.Fatalf("纯孤立标签空回复不得发出 finish_reason:stop: %s", body)
	}
	if strings.Contains(body, "\uFF5C") {
		t.Fatalf("孤立闭合标签未剥离: %s", body)
	}
	frames := framesFromBody(t, body)
	sawErr := false
	for _, fr := range frames {
		if _, ok := fr["error"]; ok {
			sawErr = true
		}
		if chs, ok := fr["choices"].([]any); ok {
			for _, ci := range chs {
				if c, ok := ci.(map[string]any); ok {
					if frv, _ := c["finish_reason"].(string); frv == "stop" {
						t.Fatalf("不得出现 finish_reason=stop 帧: %#v", c)
					}
				}
			}
		}
	}
	if !sawErr {
		t.Fatalf("缺少 error 帧: %s", body)
	}
}
