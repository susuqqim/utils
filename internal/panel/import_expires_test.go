package panel

import "testing"

// TestCockpitImportExpiresSeconds 秒级 expires_at 必须原样保留。
// 回归点（旧实现硬除 1000）：1790000000 / 1000 = 1790000 → 1970-01-21 过期，
// 导入的号一律被判定"AT 已过期"，第一次请求就 refresh。
func TestCockpitImportExpiresSeconds(t *testing.T) {
	a, realm, err := cockpitAuthFrom(cockpitAccount{
		UID:          "u1",
		AccessToken:  "at",
		RefreshToken: "rt",
		ExpiresAt:    1790000000,
		Domain:       "copilot.tencent.com",
	}, t.TempDir())
	if err != nil {
		t.Fatalf("cockpitAuthFrom: %v", err)
	}
	if a.ExpiresAt != 1790000000 {
		t.Fatalf("秒级 expires_at 被改写为 %d（want 1790000000；/1000 会造成 1970 过期）", a.ExpiresAt)
	}
	if realm != "cn" {
		t.Fatalf("realm=%q want cn（copilot.tencent.com 回落）", realm)
	}
}

// TestCockpitImportExpiresMillis 毫秒级 expires_at 正确降为秒。
func TestCockpitImportExpiresMillis(t *testing.T) {
	a, _, err := cockpitAuthFrom(cockpitAccount{
		UID:          "u1",
		AccessToken:  "at",
		RefreshToken: "rt",
		ExpiresAt:    1790000000123,
	}, t.TempDir())
	if err != nil {
		t.Fatalf("cockpitAuthFrom: %v", err)
	}
	if a.ExpiresAt != 1790000000 {
		t.Fatalf("毫秒 expires_at → %d, want 1790000000", a.ExpiresAt)
	}
}

// TestCockpitImportExpiresMissingKeepsZero 缺省/0 保持 0（未知），不得伪造 +365 天。
// NeedsRefresh 见 0 会触发一次 refresh 补齐真实到期时间；伪造值会让面板与
// refresh 失败都永远"看起来正常"。
func TestCockpitImportExpiresMissingKeepsZero(t *testing.T) {
	for _, v := range []int64{0, -1} {
		a, _, err := cockpitAuthFrom(cockpitAccount{
			UID:          "u1",
			AccessToken:  "at",
			RefreshToken: "rt",
			ExpiresAt:    v,
		}, t.TempDir())
		if err != nil {
			t.Fatalf("cockpitAuthFrom(v=%d): %v", v, err)
		}
		if a.ExpiresAt != 0 {
			t.Fatalf("expires_at=%d 应保持 0（未知），got %d（疑似伪造到期时间）", v, a.ExpiresAt)
		}
		if !a.NeedsRefresh(0) {
			t.Fatalf("expires_at=%d 保持 0 后 NeedsRefresh 应为 true（需 refresh 补齐到期时间）", v)
		}
	}
}

// TestCockpitImportRealmExplicitAndFallback realm 解析：显式 cn/global 优先，
// 缺省/非法值回落 domain 推断（workbuddy.ai 家族 → global）。
func TestCockpitImportRealmExplicitAndFallback(t *testing.T) {
	cases := []struct {
		name       string
		domain     string
		realm      string
		wantRealm  string // cockpitAuthFrom 返回的 realm（导入当次用来选签到/激活通道）
		wantStored string // auth 文件里落盘的 realm 标识
	}{
		{"explicit_global_beats_cn_domain", "copilot.tencent.com", "global", "global", "global"},
		{"explicit_global_is_case_insensitive", "copilot.tencent.com", " Global ", "global", "global"},
		{"explicit_cn_stored", "www.workbuddy.ai", "cn", "cn", "cn"},
		{"fallback_global_domain", "www.workbuddy.ai", "", "global", "global"},
		{"fallback_cn_domain", "copilot.tencent.com", "", "cn", "cn"},
		{"fallback_empty_domain_is_cn", "", "", "cn", "cn"},
		{"invalid_realm_falls_back_to_domain", "www.workbuddy.ai", "weird", "global", "global"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, realm, err := cockpitAuthFrom(cockpitAccount{
				UID:          "u1",
				AccessToken:  "at",
				RefreshToken: "rt",
				Domain:       c.domain,
				Realm:        c.realm,
			}, t.TempDir())
			if err != nil {
				t.Fatalf("cockpitAuthFrom: %v", err)
			}
			if realm != c.wantRealm {
				t.Errorf("导入 realm=%q want %q", realm, c.wantRealm)
			}
			if got := a.RealmStored(); got != c.wantStored {
				t.Errorf("落盘 realm 标识=%q want %q", got, c.wantStored)
			}
		})
	}
}

// TestCockpitImportRejectsIncompleteRows 缺字段/非法 uid 仍按原口径拒绝（映射抽函数后零回归）。
func TestCockpitImportRejectsIncompleteRows(t *testing.T) {
	cases := []cockpitAccount{
		{UID: "", AccessToken: "at", RefreshToken: "rt"},
		{UID: "u1", AccessToken: "", RefreshToken: "rt"},
		{UID: "u1", AccessToken: "at", RefreshToken: ""},
		{UID: "bad/uid", AccessToken: "at", RefreshToken: "rt"},
	}
	for _, acc := range cases {
		if _, _, err := cockpitAuthFrom(acc, t.TempDir()); err == nil {
			t.Fatalf("应拒绝非法行: %+v", acc)
		}
	}
}
