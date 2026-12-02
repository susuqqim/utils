package pool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

// TestMarkRenewDeadSurfacesInStatus MarkRenewDead 后 List()/Status() 透出 renew_dead
// + 正确的 access_expires，且不改 disabled/paused/冷却（AT 仍可用的号照常出流量）。
func TestMarkRenewDeadSurfacesInStatus(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 1790000000})

	if st, _ := p.Status("u1"); st.RenewDead {
		t.Fatal("precondition: 新账号不应是 renew_dead")
	}

	p.MarkRenewDead("u1")

	list := p.List()
	if len(list) != 1 {
		t.Fatalf("List() len=%d want 1", len(list))
	}
	st := list[0]
	if !st.RenewDead {
		t.Fatalf("MarkRenewDead 后 List() 应透出 RenewDead=true: %+v", st)
	}
	if want := time.Unix(1790000000, 0); !st.AccessExpires.Equal(want) {
		t.Errorf("AccessExpires=%v want %v", st.AccessExpires, want)
	}
	// 只置运行态标记：不参与选号状态机。
	if st.Disabled || st.Paused || st.Cooling {
		t.Errorf("RenewDead 不应改 disabled/paused/cooling: %+v", st)
	}
}

// TestAccessExpiresZeroWhenUnknown 未知到期时间（0/缺省）→ 零值 time.Time，不臆造时间。
func TestAccessExpiresZeroWhenUnknown(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt"})
	st, ok := p.Status("u1")
	if !ok {
		t.Fatal("no status")
	}
	if !st.AccessExpires.IsZero() {
		t.Fatalf("AccessExpires 应为零值（未知），got %v", st.AccessExpires)
	}
	if st.RenewDead {
		t.Fatal("未标记时 RenewDead 应为 false")
	}
}

// TestNoteSuccessKeepsRenewDead 【核心不变量】RT 已死但 AT 仍有效时，chat 请求每次
// 200 都会走 NoteSuccess；它**绝不能**清 renewDead，否则「不可续期」标记永远看不到。
func TestNoteSuccessKeepsRenewDead(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 1790000000})
	p.MarkRenewDead("u1")

	for i := 0; i < 3; i++ { // 多次成功都不能把标记抹掉
		p.NoteSuccess("u1")
		st, _ := p.Status("u1")
		if !st.RenewDead {
			t.Fatalf("第 %d 次 NoteSuccess 后 RenewDead 被清除（不变量破坏：AT 有效期的号永远看不到需重新授权）", i+1)
		}
	}
	if st, _ := p.Status("u1"); st.SuccessCount != 3 {
		t.Errorf("SuccessCount=%d want 3", st.SuccessCount)
	}
}

// TestRenewDeadClearedByCredentialRenewal 只有"凭证换新/人工处理"的路径才清标记：
// ClearSessionDead（refresh 成功）、Revive、ReviveDisabled、Add（重登/导入新 RT）。
func TestRenewDeadClearedByCredentialRenewal(t *testing.T) {
	cases := []struct {
		name  string
		clear func(p *Pool)
	}{
		{"ClearSessionDead_refresh_success", func(p *Pool) { p.ClearSessionDead("u1") }},
		{"Revive_manual", func(p *Pool) { p.Revive("u1") }},
		{"ReviveDisabled_manual", func(p *Pool) { p.ReviveDisabled("u1") }},
		{"Add_new_refresh_token", func(p *Pool) {
			p.Add(&auth.Auth{UID: "u1", AccessToken: "at2", RefreshToken: "rt2"})
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := New("")
			p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt"})
			p.MarkRenewDead("u1")
			if st, _ := p.Status("u1"); !st.RenewDead {
				t.Fatal("precondition: 应已标记 renew_dead")
			}
			c.clear(p)
			if st, _ := p.Status("u1"); st.RenewDead {
				t.Fatalf("%s 后 RenewDead 应被清除", c.name)
			}
		})
	}
}

// TestRenewDeadUnknownUIDNoop 不存在的 uid 为空操作（不 panic）。
func TestRenewDeadUnknownUIDNoop(t *testing.T) {
	p := New("")
	p.MarkRenewDead("nope")
	if _, ok := p.Status("nope"); ok {
		t.Fatal("不存在的 uid 不应凭空出现状态")
	}
}

// TestRenewDeadNotPersisted renewDead 是运行态：不写进 state.json（重启后重新探测）。
func TestRenewDeadNotPersisted(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt"})
	p.Disable("u1", "some reason") // 触发 dirty，确保 state.json 真的被写
	p.MarkRenewDead("u1")
	p.Flush()

	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	if strings.Contains(string(raw), "renew") {
		t.Fatalf("renew_dead 不应落盘（运行态），state.json 含 renew* 键:\n%s", raw)
	}
}

// TestSessionDeadFailsAccessor SessionDeadFails(uid) 与 Status.SessionDeadFails 同步，
// 计数归零（成功/refresh 成功）后都回到 0；未知 uid 返回 0。
func TestSessionDeadFailsAccessor(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt"})

	if got := p.SessionDeadFails("u1"); got != 0 {
		t.Fatalf("初始 SessionDeadFails=%d want 0", got)
	}
	p.NoteSessionDead("u1")
	p.NoteSessionDead("u1")
	if got := p.SessionDeadFails("u1"); got != 2 {
		t.Fatalf("两次 12153 后 SessionDeadFails=%d want 2", got)
	}
	if st, _ := p.Status("u1"); st.SessionDeadFails != 2 {
		t.Fatalf("Status.SessionDeadFails=%d want 2", st.SessionDeadFails)
	}

	p.ClearSessionDead("u1")
	if got := p.SessionDeadFails("u1"); got != 0 {
		t.Fatalf("ClearSessionDead 后 SessionDeadFails=%d want 0", got)
	}
	if st, _ := p.Status("u1"); st.SessionDeadFails != 0 {
		t.Fatalf("ClearSessionDead 后 Status.SessionDeadFails=%d want 0", st.SessionDeadFails)
	}
	if got := p.SessionDeadFails("nope"); got != 0 {
		t.Fatalf("未知 uid SessionDeadFails=%d want 0", got)
	}
}

// TestMarkRenewDeadDoesNotBlockPick 标记不可续期不影响选号：AT 未过期前该号照常出流量。
func TestMarkRenewDeadDoesNotBlockPick(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 1790000000})
	if got := p.Pick(); got == nil || got.UID != "u1" {
		t.Fatalf("precondition: 账号应可选, got %+v", got)
	}
	p.MarkRenewDead("u1")
	if got := p.Pick(); got == nil || got.UID != "u1" {
		t.Fatalf("renew_dead 不应影响选号（AT 仍有效）, got %+v", got)
	}
	if uids := p.AvailableUIDs(); len(uids) != 1 || uids[0] != "u1" {
		t.Fatalf("renew_dead 不应移出可用列表, got %v", uids)
	}
}
