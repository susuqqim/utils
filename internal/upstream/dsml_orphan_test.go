// dsml_orphan_test.go 覆盖「缺 calls 包裹的裸 invoke」纯观测打点（MarkupRepair.orphan）。
//
// 处置口径：裸 invoke 没有 markupOpen/markupClose 包裹，修复层无法把它还原成 tool_calls；
// 正文按原样透出（Orphan() 计数供 handler 打 WARN）。**新规格 P1-2**：块外孤立 DSML
// 闭合标签（单/双竖线 parameter/invoke/calls）会被剥离，因此夹具里裸 invoke 自带的
// 闭合标签不再逐字保留；块内（被拒绝的包裹）闭合标签仍由原文回吐路径逐字保留。
//
// 每个用例都顺带验证两条不变量：
//   - 除被成功转换的完整块与块外孤立闭合标签外，透出字节与输入逐字相同；
//   - 每个字节最多只出现在一次 Feed/Flush 的计数里 → 绝不双计（跨分片的头可能漏计）。
package upstream

import (
	"strings"
	"testing"
)

// feedAll 依次喂入 chunks 并收尾，返回累计透出文本与累计还原出的调用。
func feedAll(r *MarkupRepair, chunks []string) (string, []MarkupCall) {
	var sb strings.Builder
	var calls []MarkupCall
	for _, c := range chunks {
		emit, got := r.Feed(c)
		sb.WriteString(emit)
		calls = append(calls, got...)
	}
	sb.WriteString(r.Flush())
	return sb.String(), calls
}

// stripOrphanClosesForOrphanTest 计算「块外孤立闭合标签被剥离」后的预期正文。
// 仅供本文件里含裸 invoke 夹具的整段/分片断言使用（块内闭合标签不在此列）。
func stripOrphanClosesForOrphanTest(s string) string {
	return strings.NewReplacer(markupParamClose, "", markupInvokeClose, "").Replace(s)
}

// --- 纯裸 invoke 计数 -------------------------------------------------------

func TestMarkupOrphanCountsBareInvokes(t *testing.T) {
	cases := []struct {
		name string
		text string
		want int
	}{
		{
			name: "单条裸 invoke 夹在正文里",
			text: "先看下目录：\n" + mkInvoke("exec_command", mkParam("cmd", "ls -la")) + "\n就这样。",
			want: 1,
		},
		{
			name: "两条裸 invoke 连续出现",
			text: mkInvoke("exec_command", mkParam("cmd", "pwd")) + "\n" +
				mkInvoke("write_stdin", mkParam("chars", "y")),
			want: 2,
		},
		{
			name: "同一条 invoke 里多参数只算一个头",
			text: mkInvoke("exec_command", mkParam("cmd", "ls"), mkParam("cwd", "/tmp")),
			want: 1,
		},
		{
			name: "正文提到 invoke 字样但无标记",
			text: "the invoke of the tool is fine; call invoke() again",
			want: 0,
		},
		{
			name: "只有闭合标记与 parameter头",
			text: markupInvokeClose + markupParamClose + mkParam("cmd", "ls"),
			want: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := NewMarkupRepair(testTools, false)
			out, calls := feedAll(r, []string{c.text})
			if wantOut := stripOrphanClosesForOrphanTest(c.text); out != wantOut {
				t.Fatalf("裸 invoke 除块外孤立闭合标签外必须原样透出\n得到: %q\n期望: %q", out, wantOut)
			}
			if len(calls) != 0 {
				t.Fatalf("裸 invoke 不该被还原成 tool_calls，得到 %d 个", len(calls))
			}
			if r.Seen() != 0 || r.Converted() != 0 || r.Rejected() != 0 {
				t.Fatalf("裸 invoke 不应进入块态计数: seen=%d converted=%d rejected=%d",
					r.Seen(), r.Converted(), r.Rejected())
			}
			if got := r.Orphan(); got != c.want {
				t.Fatalf("Orphan() = %d, 期望 %d", got, c.want)
			}
		})
	}
}

// --- 合法包裹不误计 ---------------------------------------------------------

func TestMarkupOrphanNotCountedForWrappedBlock(t *testing.T) {
	text := "开始\n" + mkBlock(mkInvoke("exec_command", mkParam("cmd", "ls"))) + "\n结束"
	r := NewMarkupRepair(testTools, false)
	out, calls := feedAll(r, []string{text})
	if len(calls) != 1 || calls[0].Name != "exec_command" {
		t.Fatalf("合法包裹应还原出 1 个 exec_command，得到 %+v", calls)
	}
	if r.Seen() != 1 || r.Converted() != 1 || r.Rejected() != 0 {
		t.Fatalf("块计数不符: seen=%d converted=%d rejected=%d", r.Seen(), r.Converted(), r.Rejected())
	}
	if got := r.Orphan(); got != 0 {
		t.Fatalf("合法包裹的 invoke 头不该计为孤儿，得到 %d", got)
	}
	if strings.Contains(out, markupPipe) {
		t.Fatalf("被转换的块不该留在正文里: %q", out)
	}
}

// --- 拒绝包裹不双计 ---------------------------------------------------------

func TestMarkupOrphanNotCountedForRejectedBlock(t *testing.T) {
	// 工具名不在声明名单里 → 整块判定不通过、原文回吐。块内虽有 invoke 头，也不算
	// 孤儿（它归 rejected 台账）；后面再跟一条真裸 invoke，只能计 1，不能重复计。
	rejected := mkBlock(mkInvoke("danger_tool", mkParam("cmd", "rm -rf /")))
	bare := mkInvoke("exec_command", mkParam("cmd", "ls"))
	cases := []struct {
		name    string
		text    string
		wantOut string
		want    int
	}{
		{"只有被拒绝的包裹", "前言\n" + rejected + "\n后记", "前言\n" + rejected + "\n后记", 0},
		{"被拒绝的包裹 + 一条裸 invoke", rejected + "\n" + bare, rejected + "\n" + stripOrphanClosesForOrphanTest(bare), 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := NewMarkupRepair(testTools, false)
			out, calls := feedAll(r, []string{c.text})
			if out != c.wantOut {
				t.Fatalf("被拒绝的块必须逐字回吐（块外孤立闭合标签剥离）\n得到: %q\n期望: %q", out, c.wantOut)
			}
			if len(calls) != 0 {
				t.Fatalf("被拒绝的块不该还原出调用，得到 %d 个", len(calls))
			}
			if r.Seen() != 1 || r.Rejected() != 1 || r.Converted() != 0 {
				t.Fatalf("块计数不符: seen=%d rejected=%d converted=%d", r.Seen(), r.Rejected(), r.Converted())
			}
			if got := r.Orphan(); got != c.want {
				t.Fatalf("Orphan() = %d, 期望 %d（拒绝块不与孤儿重复计）", got, c.want)
			}
		})
	}
}

// --- 混合场景 ---------------------------------------------------------------

func TestMarkupOrphanMixedWithWrappedBlock(t *testing.T) {
	bare := mkInvoke("exec_command", mkParam("cmd", "ls"))
	wrapped := mkBlock(mkInvoke("write_stdin", mkParam("chars", "q")))
	text := bare + "\n" + wrapped + "\n" + bare

	r := NewMarkupRepair(testTools, false)
	out, calls := feedAll(r, []string{text})
	if len(calls) != 1 || calls[0].Name != "write_stdin" {
		t.Fatalf("只应还原包裹块里的 1 个 write_stdin，得到 %+v", calls)
	}
	if r.Seen() != 1 || r.Converted() != 1 || r.Rejected() != 0 {
		t.Fatalf("块计数不符: seen=%d converted=%d rejected=%d", r.Seen(), r.Converted(), r.Rejected())
	}
	if got := r.Orphan(); got != 2 {
		t.Fatalf("前后两条裸 invoke 应计 2 个孤儿，得到 %d", got)
	}
	if n := strings.Count(out, `invoke name="exec_command"`); n != 2 {
		t.Fatalf("两条裸 invoke 应原样留在正文里，得到 %d 条: %q", n, out)
	}
	if strings.Contains(out, markupClose) {
		t.Fatalf("包裹块被转换后不该留在正文里: %q", out)
	}
}

// --- 分片：跨 Feed 累积且不双计 ---------------------------------------------

func TestMarkupOrphanCountedAcrossChunksWithoutDoubleCount(t *testing.T) {
	// 第一片故意停在 markupOpen 的公共前缀上（会被 hold），第二片才把头补齐：
	// hold 里的字节在 Feed 不计数，只有真正透出时才计一次 → 不能变成 2。
	prefix := "<" + markupPipe + "DSML" + markupPipe + " "
	chunks := []string{
		"我先看下：\n" + prefix,
		mkInvoke("exec_command", mkParam("cmd", "ls -la")) + "\n完",
	}
	input := strings.Join(chunks, "")
	wantOut := stripOrphanClosesForOrphanTest(input)

	r := NewMarkupRepair(testTools, false)
	out, calls := feedAll(r, chunks)
	if out != wantOut {
		t.Fatalf("分片透出必须与整段一致\n得到: %q\n期望: %q", out, wantOut)
	}
	if len(calls) != 0 {
		t.Fatalf("不该还原出调用，得到 %d 个", len(calls))
	}
	if got := r.Orphan(); got != 1 {
		t.Fatalf("跨分片累积应计 1 个孤儿（hold 重放不得双计），得到 %d", got)
	}

	// 反证：同一条裸 invoke 在单分片里也是 1，与分片方式无关（此处分片点落在安全处）。
	one := NewMarkupRepair(testTools, false)
	feedAll(one, []string{input})
	if got := one.Orphan(); got != 1 {
		t.Fatalf("单分片应同样计 1，得到 %d", got)
	}
}

func TestMarkupOrphanSplitHeaderUnderCountsNotDoubleCounts(t *testing.T) {
	// 增量边界切在 invoke 头内部（上游任意分片都可能这样切）。计数按「每次透出文本」
	// 跑正则，跨片被切开的头认不出来 → 漏计。这是纯观测的**下限**保证：宁可少数，
	// 绝不双计、绝不动字节。
	full := mkInvoke("exec_command", mkParam("cmd", "ls"))
	cut := strings.Index(full, "invoke") + len("inv")
	chunks := []string{full[:cut], full[cut:]}

	r := NewMarkupRepair(testTools, false)
	out, calls := feedAll(r, chunks)
	if wantOut := stripOrphanClosesForOrphanTest(full); out != wantOut {
		t.Fatalf("切在头内部也必须逐字透出（块外孤立闭合标签剥离）\n得到: %q\n期望: %q", out, wantOut)
	}
	if len(calls) != 0 {
		t.Fatalf("不该还原出调用，得到 %d 个", len(calls))
	}
	if got := r.Orphan(); got != 0 {
		t.Fatalf("跨片头应漏计（不双计、不改字节），得到 %d", got)
	}
}

// --- Flush 尾部 -------------------------------------------------------------

func TestMarkupOrphanUnclosedBlockCountedAtFlush(t *testing.T) {
	// 未闭合的包裹块（上游在块中间断流）：Flush 把 markupOpen + 块内原文一起回吐，
	// 块内 invoke 头因此以纯文本泄漏到正文——与裸 invoke 同口径计入孤儿。
	text := markupOpen + "\n" + mkInvoke("exec_command", mkParam("cmd", "ls"))
	r := NewMarkupRepair(testTools, false)
	out, calls := feedAll(r, []string{text})
	if out != text {
		t.Fatalf("未闭合块必须逐字回吐\n得到: %q\n期望: %q", out, text)
	}
	if len(calls) != 0 {
		t.Fatalf("未闭合块不该还原出调用，得到 %d 个", len(calls))
	}
	if r.Seen() != 0 {
		t.Fatalf("没有闭合标记不该计入 seen，得到 %d", r.Seen())
	}
	if got := r.Orphan(); got != 1 {
		t.Fatalf("未闭合块泄漏的 invoke 头应计 1 个孤儿，得到 %d", got)
	}
}

func TestMarkupOrphanTruncatedPrefixAtFlushCountsNothing(t *testing.T) {
	// 尾部只留下 markupOpen 的残片：透出它，但没有任何 invoke 头可计。
	r := NewMarkupRepair(testTools, false)
	out, _ := feedAll(r, []string{"done <" + markupPipe})
	if want := "done <" + markupPipe; out != want {
		t.Fatalf("残片必须透出\n得到: %q\n期望: %q", out, want)
	}
	if got := r.Orphan(); got != 0 {
		t.Fatalf("残片不该计孤儿，得到 %d", got)
	}
}

// --- 非流式 -----------------------------------------------------------------

func TestMarkupOrphanNonStreamAggregated(t *testing.T) {
	bare := "看下目录：\n" + mkInvoke("exec_command", mkParam("cmd", "ls -la"))
	wrapped := mkBlock(mkInvoke("exec_command", mkParam("cmd", "ls -la")))

	cases := []struct {
		name          string
		content       string
		wantOrphan    int
		wantConverted int
		wantToolCalls bool
	}{
		{"裸 invoke 只打点不改正文", bare, 1, 0, false},
		{"合法包裹照旧还原", wrapped, 0, 1, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			msg := map[string]any{"role": "assistant", "content": c.content}
			resp := map[string]any{
				"choices": []any{
					map[string]any{"message": msg, "finish_reason": "stop"},
				},
			}
			r := RepairAggregatedResponse(resp, testTools, false)
			if got := r.Orphan(); got != c.wantOrphan {
				t.Fatalf("Orphan() = %d, 期望 %d", got, c.wantOrphan)
			}
			if got := r.Converted(); got != c.wantConverted {
				t.Fatalf("Converted() = %d, 期望 %d", got, c.wantConverted)
			}
			tcs, hasTC := msg["tool_calls"]
			if hasTC != c.wantToolCalls {
				t.Fatalf("message.tool_calls 存在性 = %v, 期望 %v", hasTC, c.wantToolCalls)
			}
			if c.wantToolCalls {
				if arr, ok := tcs.([]any); !ok || len(arr) != 1 {
					t.Fatalf("应写入 1 个 tool_call，得到 %#v", tcs)
				}
				if got, _ := msg["content"].(string); strings.Contains(got, markupPipe) {
					t.Fatalf("被转换的块不该留在 content 里: %q", got)
				}
				return
			}
			if got, _ := msg["content"].(string); got != stripOrphanClosesForOrphanTest(c.content) {
				t.Fatalf("裸 invoke 的 content 除块外孤立闭合标签外必须原样保留\n得到: %q\n期望: %q", got, stripOrphanClosesForOrphanTest(c.content))
			}
		})
	}
}

// --- nil 接收者 / 未启用 ----------------------------------------------------

func TestMarkupOrphanNilReceiverAndDisabled(t *testing.T) {
	var nilRepair *MarkupRepair
	if got := nilRepair.Orphan(); got != 0 {
		t.Fatalf("nil 接收者 Orphan() = %d, 期望 0", got)
	}
	if got := nilRepair.Converted(); got != 0 {
		t.Fatalf("nil 接收者 Converted() = %d, 期望 0", got)
	}
	if got := nilRepair.Seen(); got != 0 {
		t.Fatalf("nil 接收者 Seen() = %d, 期望 0", got)
	}
	if got := nilRepair.Rejected(); got != 0 {
		t.Fatalf("nil 接收者 Rejected() = %d, 期望 0", got)
	}

	// 未启用（名单为空且不允许未知工具）：Feed 恒等透传，也不做孤儿计数。
	off := NewMarkupRepair(nil, false)
	text := mkInvoke("exec_command", mkParam("cmd", "ls"))
	out, calls := feedAll(off, []string{text})
	if out != text || len(calls) != 0 {
		t.Fatalf("未启用时应恒等透传，得到 out=%q calls=%+v", out, calls)
	}
	if got := off.Orphan(); got != 0 {
		t.Fatalf("未启用时不该计数，得到 %d", got)
	}
}

// --- 计数辅助函数 -----------------------------------------------------------

func TestCountOrphanInvokes(t *testing.T) {
	cases := []struct {
		name string
		s    string
		want int
	}{
		{"空串", "", 0},
		{"无 invoke 字样", "plain assistant text", 0},
		{"提到 invoke 但不是头", "please invoke the tool later", 0},
		{"单条 invoke 头", mkInvoke("exec_command", mkParam("cmd", "ls")), 1},
		{"两条 invoke 头", mkInvoke("exec_command") + mkInvoke("write_stdin"), 2},
		{"只有 parameter 与闭合标记", mkParam("cmd", "ls") + markupInvokeClose + markupParamClose, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := countOrphanInvokes(c.s); got != c.want {
				t.Fatalf("countOrphanInvokes(%q) = %d, 期望 %d", c.s, got, c.want)
			}
		})
	}
}
