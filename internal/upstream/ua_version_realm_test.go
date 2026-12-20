// ua_version_realm_test.go 出站 UA / 身份头版本段的**域自适应**断言。
//
// 背景（2026-12 版本对齐）：官方国内版与国际版是两条独立发版线，版本号不齐 ——
// CN 桌面端 5.13.2（内置 CLI 2.185.0）、global 桌面端 5.12.5（内置 CLI 2.181.0）。用国际版
// 版本号冒充国内客户端（或反之）会让 UA 与账号所属渠道对不上，是上游风控噪音源，
// 因此版本段必须按 realm 取（clientVersionFor / cliVersionFor），并保证 UA 与 X-IDE-Version 同域同值。
package upstream

import (
	"testing"

	"workbuddy2api/internal/auth"
)

// globalAuthForTest 构造一个 global realm 账号（domain 后缀判定）。
func globalAuthForTest() *auth.Auth {
	return &auth.Auth{AccessToken: "at", UID: "g1", Domain: "www.workbuddy.ai"}
}

// cnAuthForTest 构造一个 CN realm 账号（无 global 域）。
func cnAuthForTest() *auth.Auth {
	return &auth.Auth{AccessToken: "at", UID: "c1"}
}

// TestClientVersionForRealm 版本段的域分流 + 覆盖优先级：
// 显式 ClientVersion > global 默认 5.12.5 > CN 默认 5.13.2；nil Client / nil Auth 不 panic。
func TestClientVersionForRealm(t *testing.T) {
	var nilClient *Client
	for _, tc := range []struct {
		name string
		c    *Client
		a    *auth.Auth
		want string
	}{
		{"nil_both", nilClient, nil, "5.13.2"},
		{"nil_auth", &Client{}, nil, "5.13.2"},
		{"cn", &Client{}, cnAuthForTest(), "5.13.2"},
		{"global", &Client{}, globalAuthForTest(), "5.12.5"},
		{"global_codebuddy_ai", &Client{}, &auth.Auth{UID: "g2", Domain: "codebuddy.ai"}, "5.12.5"},
		{"override_cn", &Client{ClientVersion: "6.0.0"}, cnAuthForTest(), "6.0.0"},
		{"override_global", &Client{ClientVersion: "6.0.0"}, globalAuthForTest(), "6.0.0"},
		{"nil_client_cn", nilClient, cnAuthForTest(), "5.13.2"},
		{"nil_client_global", nilClient, globalAuthForTest(), "5.12.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.c.clientVersionFor(tc.a); got != tc.want {
				t.Errorf("clientVersionFor = %q want %q", got, tc.want)
			}
		})
	}
	// 常量本身即官方当前分发包版本（改版本必须同时改断言，防"只改常量不改行为"）。
	if defaultClientVersion != "5.13.2" || defaultClientVersionGlobal != "5.12.5" ||
		defaultCliVersion != "2.185.0" || defaultCliVersionGlobal != "2.181.0" {
		t.Errorf("版本常量 = %q/%q/%q/%q want 5.13.2/5.12.5/2.185.0/2.181.0",
			defaultClientVersion, defaultClientVersionGlobal, defaultCliVersion, defaultCliVersionGlobal)
	}
}

// TestUARealmVersionsThroughChatHeaders ChatHeaders 实际出站头：CN → 5.13.2，
// global → 5.12.5，且 X-IDE-Version 与 UA 版本段一致（自洽，不混搭）。
func TestUARealmVersionsThroughChatHeaders(t *testing.T) {
	for _, tc := range []struct {
		name    string
		a       *auth.Auth
		wantUA  string
		wantVer string
	}{
		{"cn", cnAuthForTest(), defaultUAString, "5.13.2"},
		{"global", globalAuthForTest(), globalUAString, "5.12.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := mustRequest(t)
			(&Client{}).ChatHeaders(req, tc.a, "", ChatMeta{})
			if got := req.Header.Get("User-Agent"); got != tc.wantUA {
				t.Errorf("UA = %q want %q", got, tc.wantUA)
			}
			if got := req.Header.Get("X-IDE-Version"); got != tc.wantVer {
				t.Errorf("X-IDE-Version = %q want %q（须与 UA 版本段一致）", got, tc.wantVer)
			}
		})
	}
}

// TestUAExplicitOverrideWinsBothRealms 用户显式覆盖在 CN / global 上同样生效：
//   - user_agent 全路径最高优先（与域无关）；
//   - client_version 覆盖时两域都用用户值，CLI 段保持内置默认。
func TestUAExplicitOverrideWinsBothRealms(t *testing.T) {
	for _, a := range []*auth.Auth{cnAuthForTest(), globalAuthForTest()} {
		req := mustRequest(t)
		(&Client{UserAgent: "UAOverride/9"}).ChatHeaders(req, a, "", ChatMeta{})
		if got := req.Header.Get("User-Agent"); got != "UAOverride/9" {
			t.Errorf("[%s] user_agent 覆盖 UA = %q want UAOverride/9", a.UID, got)
		}
	}
	for _, a := range []*auth.Auth{cnAuthForTest(), globalAuthForTest()} {
		want := "WorkBuddy/6.0.0 WorkBuddy/6.0.0 CLI/" + defaultCliVersion
		if a.IsGlobal() {
			want = "WorkBuddy/6.0.0 WorkBuddy AI/6.0.0 CLI/" + defaultCliVersionGlobal
		}
		req := mustRequest(t)
		(&Client{ClientVersion: "6.0.0"}).ChatHeaders(req, a, "", ChatMeta{})
		if got := req.Header.Get("User-Agent"); got != want {
			t.Errorf("[%s] client_version 覆盖 UA = %q want %q", a.UID, got, want)
		}
		if got := req.Header.Get("X-IDE-Version"); got != "6.0.0" {
			t.Errorf("[%s] client_version 覆盖 X-IDE-Version = %q want 6.0.0", a.UID, got)
		}
	}
}

// TestBillingUARealmVersion billing/checkin 单段 UA 同样按域取版本段（无论是否配置 ClientName）。
func TestBillingUARealmVersion(t *testing.T) {
	for _, tc := range []struct {
		name string
		c    *Client
	}{
		{"client_name_set", &Client{ClientName: "WorkBuddy"}},
		{"client_name_empty", &Client{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.c.billingUAFor(cnAuthForTest()); got != "WorkBuddy/5.13.2" {
				t.Errorf("billingUAFor(cn) = %q want WorkBuddy/5.13.2", got)
			}
			if got := tc.c.billingUAFor(globalAuthForTest()); got != "WorkBuddy/5.12.5" {
				t.Errorf("billingUAFor(global) = %q want WorkBuddy/5.12.5", got)
			}
			// 无账号上下文的老入口保持 CN 形态（零回归）。
			if got := tc.c.billingUA(); got != "WorkBuddy/5.13.2" {
				t.Errorf("billingUA() = %q want WorkBuddy/5.13.2", got)
			}
		})
	}
}

// TestDefaultLoginUA DefaultLoginUA 按 realm 返回与主路同源的官方 UA（含空白与大小写规范化）。
func TestDefaultLoginUA(t *testing.T) {
	for _, tc := range []struct {
		realm string
		want  string
	}{
		{"cn", defaultUAString},
		{"", defaultUAString},
		{"global", globalUAString},
		{" GLOBAL ", globalUAString},
	} {
		if got := DefaultLoginUA(tc.realm); got != tc.want {
			t.Errorf("DefaultLoginUA(%q) = %q want %q", tc.realm, got, tc.want)
		}
	}
}

// TestDesktopUAVersionAligned 桌面指纹链路（desktop.go）与 chat 主路同源：
// UA / ideVersion / extVersion 都取自默认常量，不得再次写死旧版本号（回退即红）。
func TestDesktopUAVersionAligned(t *testing.T) {
	if desktopUA != defaultUAString {
		t.Errorf("desktopUA = %q want %q（须与 CN chat 主路同形，避免两处漂移）", desktopUA, defaultUAString)
	}
	fp := desktopFingerprint(&auth.Auth{UID: "u-dt"})
	if fp["ideVersion"] != defaultClientVersion || fp["extVersion"] != defaultClientVersion {
		t.Errorf("桌面指纹 ideVersion/extVersion = %v/%v want %q",
			fp["ideVersion"], fp["extVersion"], defaultClientVersion)
	}
}
