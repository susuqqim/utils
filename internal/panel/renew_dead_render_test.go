// renew_dead_render_test.go 钉住面板「不可续期」提示的渲染口径：
// 有未过期 access_expires → 剩余时长 + 后断服务；已过期/缺失 → 到期即断服务。
// 用 node 跑真实 app.js 片段（与 TestAppJSExpirySummary 同一体例），防"文案改着改着
// 变成误导性承诺"（例如把 0/未知到期时间渲染成具体天数）。
package panel

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestAppJSRenewDeadHint(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; renew-dead render test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
function slice(a, b) {
  const s = src.indexOf(a), e = src.indexOf(b);
  if (s < 0 || e < 0 || e <= s) throw new Error('marker not found: ' + a + ' / ' + b);
  return src.slice(s, e);
}
const helpers = slice('function esc(', 'function rateLimitMeta');
const cards = slice('function checkinBadge(', 'function expiryHint(');
const ctx = { Date, Math, Number, String, isFinite };
vm.createContext(ctx);
vm.runInContext(helpers + '\n' + cards +
  '\nthis.renewDeadText=renewDeadText;this.renewDeadTag=renewDeadTag;this.renewDeadHint=renewDeadHint;', ctx);
const now = Date.now();
const live = new Date(now + 3.5 * 86400000).toISOString(); // 3 天 12 小时
const soon = new Date(now + 5 * 3600000).toISOString();     // 5 小时
const past = new Date(now - 3600000).toISOString();
process.stdout.write(JSON.stringify({
  none: ctx.renewDeadHint({ renew_dead: false, access_expires: live }),
  tag: ctx.renewDeadTag({ renew_dead: true }),
  tagOff: ctx.renewDeadTag({ renew_dead: false }),
  live: ctx.renewDeadText({ access_expires: live }),
  soon: ctx.renewDeadText({ access_expires: soon }),
  past: ctx.renewDeadText({ access_expires: past }),
  zero: ctx.renewDeadText({ access_expires: '0001-01-01T00:00:00Z' }),
  missing: ctx.renewDeadText({}),
  hint: ctx.renewDeadHint({ renew_dead: true, access_expires: live }),
}));`
	f, err := os.CreateTemp(t.TempDir(), "renew-dead-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("renew-dead render node test failed: %v\n%s", err, out)
	}
	var got struct {
		None    string `json:"none"`
		Tag     string `json:"tag"`
		TagOff  string `json:"tagOff"`
		Live    string `json:"live"`
		Soon    string `json:"soon"`
		Past    string `json:"past"`
		Zero    string `json:"zero"`
		Missing string `json:"missing"`
		Hint    string `json:"hint"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("解析 node 输出失败: %v (%s)", err, out)
	}

	if got.None != "" {
		t.Errorf("未标记不可续期时不得渲染任何提示，got %q", got.None)
	}
	if !strings.Contains(got.Tag, "不可续期") || !strings.Contains(got.Tag, "tag bad") {
		t.Errorf("标签应为 .tag.bad 的「不可续期」，got %q", got.Tag)
	}
	if got.TagOff != "" {
		t.Errorf("renew_dead=false 不得出标签，got %q", got.TagOff)
	}
	if want := "约 3 天12 小时后断服务，需重新登录"; got.Live != want {
		t.Errorf("live=%q want %q", got.Live, want)
	}
	if want := "约 5时00分后断服务，需重新登录"; got.Soon != want {
		t.Errorf("soon=%q want %q", got.Soon, want)
	}
	const expired = "access token 到期即断服务，需重新登录"
	if got.Past != expired {
		t.Errorf("past=%q want %q", got.Past, expired)
	}
	if got.Zero != expired {
		t.Errorf("零值时间（未知到期）应按已到期处理，got %q", got.Zero)
	}
	if got.Missing != expired {
		t.Errorf("缺 access_expires 应按已到期处理，got %q", got.Missing)
	}
	if !strings.Contains(got.Hint, "urgent") || !strings.Contains(got.Hint, "后断服务") {
		t.Errorf("提示块应沿用卡片 .urgent 体例，got %q", got.Hint)
	}
}
