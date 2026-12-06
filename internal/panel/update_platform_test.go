package panel

// 多平台更新清单的专项测试（QA 第一轮，2026-12-06）。
//
// 文件名刻意避开 *_linux_test.go：Go 工具链会把该后缀当作 GOOS 约束，
// 在 Windows 宿主上整份忽略，导致门禁静默不执行。Linux 专属断言另见 update_linux_test.go。
//
// 覆盖 updateManifest.Binaries JSON 兼容、selectPlatformArtifact 的平台矩阵、
// CheckUpdateForPlatform 的缓存隔离与离线 stale 兜底、betterManifest 的
// binaries 优先、FetchForApplyForPlatform、handleUpdateApply 的状态码映射、
// 以及 fillUpdateNotes 对 Linux 产物地址的 RELEASE-NOTES.md 回退推导。
// 全部通过本地 httptest 完成，不访问外网。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"workbuddy2api/internal/selfupdate"
)

// ---------- 清单构造 ----------

const (
	winURL    = "https://example.test/wb2api-core.exe"
	winSha    = "1111111111111111111111111111111111111111111111111111111111111111"
	linAmdURL = "https://example.test/wb2api-linux-amd64"
	linAmdSha = "2222222222222222222222222222222222222222222222222222222222222222"
	linArmURL = "https://example.test/wb2api-linux-arm64"
	linArmSha = "3333333333333333333333333333333333333333333333333333333333333333"
	darURL    = "https://example.test/wb2api-darwin-arm64"
	darSha    = "4444444444444444444444444444444444444444444444444444444444444444"
	msiURL    = "https://example.test/app.msi"
	msiSha    = "5555555555555555555555555555555555555555555555555555555555555555"
)

func binArt(name, url, sha string, size int64) selfupdate.MSI {
	return selfupdate.MSI{Name: name, URL: url, SHA256: sha, Size: size}
}

// multiPlatformManifest 返回带全部平台包的清单；withMSI 决定 Windows 能否一键更新。
func multiPlatformManifest(withMSI bool) updateManifest {
	m := updateManifest{
		Version:   "9.9.9",
		SHA256:    winSha,
		Size:      111,
		URLs:      []string{winURL},
		Generated: "2026-12-06T00:00:00Z",
		Notes:     "NOTES-IN-MANIFEST",
		Binaries: map[string]selfupdate.MSI{
			"windows/amd64": binArt("wb2api-core.exe", winURL, winSha, 111),
			"linux/amd64":   binArt("wb2api-linux-amd64", linAmdURL, linAmdSha, 222),
			"linux/arm64":   binArt("wb2api-linux-arm64", linArmURL, linArmSha, 333),
			"darwin/arm64":  binArt("wb2api-darwin-arm64", darURL, darSha, 444),
		},
	}
	if withMSI {
		m.MSI = &selfupdate.MSI{Name: "app.msi", URL: msiURL, SHA256: msiSha, Size: 555}
	}
	return m
}

// platformManifestServer 在 /latest.json 上返回给定清单，并在 /RELEASE-NOTES.md 返回说明。
func platformManifestServer(t *testing.T, m updateManifest, notesBody string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/latest.json"):
			_ = json.NewEncoder(w).Encode(m)
		case strings.HasSuffix(r.URL.Path, "/"+releaseNotesAsset):
			if notesBody == "" {
				http.NotFound(w, r)
				return
			}
			_, _ = fmt.Fprint(w, notesBody)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// ---------- updateManifest JSON 兼容 ----------

func TestUpdateManifestBinariesJSONCompat(t *testing.T) {
	raw := `{
	  "version": "9.9.9",
	  "sha256": "` + winSha + `",
	  "size": 111,
	  "urls": ["` + winURL + `"],
	  "msi": {"name":"app.msi","url":"` + msiURL + `","sha256":"` + msiSha + `","size":555},
	  "binaries": {
	    "linux/amd64": {"name":"wb2api-linux-amd64","url":"` + linAmdURL + `","sha256":"` + linAmdSha + `","size":222},
	    "linux/arm64": {"name":"wb2api-linux-arm64","url":"` + linArmURL + `","sha256":"` + linArmSha + `","size":333}
	  }
	}`
	var m updateManifest
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if m.MSI == nil || m.MSI.URL != msiURL {
		t.Fatalf("msi 段解析失败: %+v", m.MSI)
	}
	if len(m.Binaries) != 2 {
		t.Fatalf("binaries 数量=%d want 2", len(m.Binaries))
	}
	if b := m.Binaries["linux/amd64"]; b.URL != linAmdURL || b.Size != 222 || b.Name != "wb2api-linux-amd64" {
		t.Fatalf("linux/amd64 解析失败: %+v", b)
	}
	// 再序列化必须仍带 binaries 键（发版脚本与控制台之间的契约）。
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"binaries"`) {
		t.Fatalf("序列化结果缺少 binaries: %s", out)
	}
}

// ---------- selectPlatformArtifact ----------

func TestSelectPlatformArtifact(t *testing.T) {
	withMSI := multiPlatformManifest(true)
	noMSI := multiPlatformManifest(false)

	t.Run("windows prefers top-level and msi", func(t *testing.T) {
		art, url, sha, size, can := selectPlatformArtifact(withMSI, "windows", "amd64")
		if art == nil || art.URL != msiURL {
			t.Fatalf("windows 应返回 msi 段: %+v", art)
		}
		if url != winURL || sha != winSha || size != 111 {
			t.Fatalf("windows 顶层字段不符: url=%q sha=%q size=%d", url, sha, size)
		}
		if !can {
			t.Fatal("有 msi 段时 canApply 应为 true")
		}
	})

	t.Run("windows without msi cannot apply", func(t *testing.T) {
		art, url, _, _, can := selectPlatformArtifact(noMSI, "windows", "amd64")
		if art != nil || can {
			t.Fatalf("无 msi 段时不应可更新: art=%+v can=%v", art, can)
		}
		if url != winURL {
			t.Fatalf("仍应透出下载地址，实得 %q", url)
		}
	})

	t.Run("windows falls back to binaries when top-level missing", func(t *testing.T) {
		m := updateManifest{
			Version: "1.0.0",
			URLs:    nil,
			Binaries: map[string]selfupdate.MSI{
				"windows/amd64": binArt("wb2api-core.exe", winURL, winSha, 111),
			},
			MSI: &selfupdate.MSI{Name: "app.msi", URL: msiURL, SHA256: msiSha},
		}
		_, url, sha, size, can := selectPlatformArtifact(m, "windows", "amd64")
		if url != winURL || sha != winSha || size != 111 || !can {
			t.Fatalf("回退失败: url=%q sha=%q size=%d can=%v", url, sha, size, can)
		}
	})

	t.Run("linux picks platform artifact", func(t *testing.T) {
		for _, tc := range []struct {
			arch, url, sha string
			size           int64
		}{
			{"amd64", linAmdURL, linAmdSha, 222},
			{"arm64", linArmURL, linArmSha, 333},
		} {
			art, url, sha, size, can := selectPlatformArtifact(withMSI, "linux", tc.arch)
			if art == nil || art.URL != tc.url || art.SHA256 != tc.sha || art.Size != tc.size {
				t.Fatalf("linux/%s 产物不符: %+v", tc.arch, art)
			}
			if url != tc.url || sha != tc.sha || size != tc.size || !can {
				t.Fatalf("linux/%s 返回值不符: url=%q sha=%q size=%d can=%v", tc.arch, url, sha, size, can)
			}
			if strings.Contains(art.Name, "core.exe") {
				t.Fatalf("linux 不应拿到 Windows 产物: %+v", art)
			}
		}
	})

	t.Run("linux missing platform entry degrades", func(t *testing.T) {
		art, url, sha, size, can := selectPlatformArtifact(withMSI, "linux", "386")
		if art != nil || can {
			t.Fatalf("缺平台包时不应可更新: art=%+v can=%v", art, can)
		}
		if url != winURL || sha != winSha || size != 111 {
			t.Fatalf("应回退顶层字段: url=%q sha=%q size=%d", url, sha, size)
		}
	})

	t.Run("linux entry without sha degrades", func(t *testing.T) {
		m := multiPlatformManifest(true)
		m.Binaries["linux/amd64"] = binArt("wb2api-linux-amd64", linAmdURL, "", 222)
		art, _, _, _, can := selectPlatformArtifact(m, "linux", "amd64")
		if art != nil || can {
			t.Fatalf("缺 sha 的条目不可自更新: art=%+v can=%v", art, can)
		}
		m.Binaries["linux/amd64"] = binArt("wb2api-linux-amd64", "", linAmdSha, 222)
		if art2, _, _, _, can2 := selectPlatformArtifact(m, "linux", "amd64"); art2 != nil || can2 {
			t.Fatalf("缺 url 的条目不可自更新: art=%+v can=%v", art2, can2)
		}
	})

	t.Run("linux entry without name degrades", func(t *testing.T) {
		// P2-4 回归：只校验 URL+SHA 会让"缺 name"的条目显示可更新，点击后
		// ApplyBinary 才因 validateMSI(ErrBadMSI) 失败（502）。必须在选取阶段拒绝。
		m := multiPlatformManifest(true)
		m.Binaries["linux/amd64"] = binArt("", linAmdURL, linAmdSha, 222)
		art, url, sha, size, can := selectPlatformArtifact(m, "linux", "amd64")
		if art != nil || can {
			t.Fatalf("缺 name 的条目不可自更新: art=%+v can=%v", art, can)
		}
		if url != winURL || sha != winSha || size != 111 {
			t.Fatalf("应回退顶层字段: url=%q sha=%q size=%d", url, sha, size)
		}
		// 纯空白 name 与缺失等价（artifactValid 会 TrimSpace）。
		m.Binaries["linux/amd64"] = binArt("   ", linAmdURL, linAmdSha, 222)
		if art2, _, _, _, can2 := selectPlatformArtifact(m, "linux", "amd64"); art2 != nil || can2 {
			t.Fatalf("空白 name 的条目不可自更新: art=%+v can=%v", art2, can2)
		}
	})

	t.Run("other os exposes binaries but never applies", func(t *testing.T) {
		art, url, sha, size, can := selectPlatformArtifact(withMSI, "darwin", "arm64")
		if art != nil || can {
			t.Fatalf("darwin 无自更新实现: art=%+v can=%v", art, can)
		}
		if url != darURL || sha != darSha || size != 444 {
			t.Fatalf("darwin 应透出平台包: url=%q sha=%q size=%d", url, sha, size)
		}
		_, url, _, _, _ = selectPlatformArtifact(withMSI, "freebsd", "amd64")
		if url != winURL {
			t.Fatalf("未知平台应回退顶层地址，实得 %q", url)
		}
	})
}

// ---------- CheckUpdateForPlatform ----------

func TestCheckUpdateForPlatform(t *testing.T) {
	srv := platformManifestServer(t, multiPlatformManifest(true), "")
	isolateUpdateState(t, []string{srv.URL + "/latest.json"})

	cases := []struct {
		name         string
		goos, goarch string
		wantURL      string
		wantSha      string
		wantSize     int64
		wantCanApply bool
		wantMSI      bool
	}{
		{"windows", "windows", "amd64", winURL, winSha, 111, true, true},
		{"windows other arch keeps msi", "windows", "386", winURL, winSha, 111, true, true},
		{"linux amd64", "linux", "amd64", linAmdURL, linAmdSha, 222, true, false},
		{"linux arm64", "linux", "arm64", linArmURL, linArmSha, 333, true, false},
		{"linux missing arch", "linux", "386", winURL, winSha, 111, false, false},
		{"darwin", "darwin", "arm64", darURL, darSha, 444, false, false},
		{"unknown os", "plan9", "amd64", winURL, winSha, 111, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := CheckUpdateForPlatform(context.Background(), "1.0.0", true, c.goos, c.goarch)
			if res.Error != "" {
				t.Fatalf("不应报错: %s", res.Error)
			}
			if res.Latest != "9.9.9" || !res.Available {
				t.Fatalf("版本字段不符: latest=%q available=%v", res.Latest, res.Available)
			}
			if res.URL != c.wantURL || res.SHA256 != c.wantSha || res.Size != c.wantSize {
				t.Fatalf("产物字段不符: url=%q sha=%q size=%d", res.URL, res.SHA256, res.Size)
			}
			if res.CanApply != c.wantCanApply {
				t.Fatalf("canApply=%v want %v", res.CanApply, c.wantCanApply)
			}
			if (res.MSI != nil) != c.wantMSI {
				t.Fatalf("msi 透出=%v want %v", res.MSI != nil, c.wantMSI)
			}
			if res.CheckedAt == "" {
				t.Fatal("CheckedAt 不能为空")
			}
		})
	}
}

// 旧清单（无 binaries）必须保持既有 Windows 行为，Linux 退化到"只给下载链接"。
func TestCheckUpdateForPlatformLegacyManifest(t *testing.T) {
	legacy := updateManifest{
		Version: "9.9.9", SHA256: winSha, Size: 111, URLs: []string{winURL},
		MSI: &selfupdate.MSI{Name: "app.msi", URL: msiURL, SHA256: msiSha, Size: 555},
	}
	srv := platformManifestServer(t, legacy, "")
	isolateUpdateState(t, []string{srv.URL + "/latest.json"})

	win := CheckUpdateForPlatform(context.Background(), "1.0.0", true, "windows", "amd64")
	if !win.CanApply || win.MSI == nil || win.URL != winURL {
		t.Fatalf("旧清单 Windows 行为被破坏: %+v", win)
	}
	lin := CheckUpdateForPlatform(context.Background(), "1.0.0", true, "linux", "amd64")
	if lin.CanApply || lin.MSI != nil {
		t.Fatalf("旧清单 Linux 不应可一键更新: %+v", lin)
	}
	if lin.URL != winURL || lin.SHA256 != winSha || lin.Size != 111 {
		t.Fatalf("旧清单 Linux 应回退顶层字段: %+v", lin)
	}
	dar := CheckUpdateForPlatform(context.Background(), "1.0.0", true, "darwin", "arm64")
	if dar.CanApply || dar.URL != winURL {
		t.Fatalf("旧清单 darwin 行为不符: %+v", dar)
	}

	// 无 msi 的旧清单：Windows 也只能手动下载。
	noMSI := legacy
	noMSI.MSI = nil
	srv2 := platformManifestServer(t, noMSI, "")
	isolateUpdateState(t, []string{srv2.URL + "/latest.json"})
	win = CheckUpdateForPlatform(context.Background(), "1.0.0", true, "windows", "amd64")
	if win.CanApply {
		t.Fatalf("无 msi 段不应可更新: %+v", win)
	}
}

// 包级缓存只能服务本机平台：跨平台查询不得读到/写入别人的结论。
func TestCheckUpdateCacheScopedToHostPlatform(t *testing.T) {
	srv := platformManifestServer(t, multiPlatformManifest(true), "")
	isolateUpdateState(t, []string{srv.URL + "/latest.json"})

	host := runtime.GOOS
	hostArch := runtime.GOARCH
	var other, otherArch, hostWant, otherWant string
	switch host {
	case "windows":
		other, otherArch = "linux", "amd64"
		hostWant, otherWant = winURL, linAmdURL
	case "linux":
		other, otherArch = "windows", "amd64"
		hostWant, otherWant = linAmdURL, winURL
	default:
		t.Skipf("宿主平台 %s 不在多平台缓存用例覆盖范围", host)
	}
	if host == "linux" && hostArch == "arm64" {
		hostWant = linArmURL
	}
	if host == "linux" && hostArch != "amd64" && hostArch != "arm64" {
		t.Skipf("宿主 linux/%s 无平台包", hostArch)
	}

	first := CheckUpdateForPlatform(context.Background(), "1.0.0", false, host, hostArch)
	if first.URL != hostWant {
		t.Fatalf("本机首次检查 url=%q want %q", first.URL, hostWant)
	}

	otherRes := CheckUpdateForPlatform(context.Background(), "1.0.0", false, other, otherArch)
	if otherRes.URL != otherWant {
		t.Fatalf("非本机平台读到了被污染的缓存: url=%q want %q", otherRes.URL, otherWant)
	}

	again := CheckUpdateForPlatform(context.Background(), "1.0.0", false, host, hostArch)
	if again.URL != hostWant {
		t.Fatalf("本机缓存被非本机调用覆盖: url=%q want %q", again.URL, hostWant)
	}
}

// 网络失败时，stale 兜底必须保留 CanApply（Linux 靠它仍可一键更新）。
func TestCheckUpdateStaleRetainsCanApply(t *testing.T) {
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" {
		t.Skip("本用例验证 Windows/Linux 的 can_apply 继承")
	}
	m := multiPlatformManifest(true)
	hostWant := winURL
	if runtime.GOOS == "linux" {
		hostWant = linAmdURL
		if runtime.GOARCH == "arm64" {
			hostWant = linArmURL
		}
	}
	srv := platformManifestServer(t, m, "")
	isolateUpdateState(t, []string{srv.URL + "/latest.json"})

	first := CheckUpdateForPlatform(context.Background(), "1.0.0", true, runtime.GOOS, runtime.GOARCH)
	if !first.CanApply || first.URL != hostWant {
		t.Fatalf("在线检查结果不符: %+v", first)
	}

	srv.Close()
	stale := CheckUpdateForPlatform(context.Background(), "1.0.0", true, runtime.GOOS, runtime.GOARCH)
	if !stale.Stale {
		t.Fatalf("离线应标记 stale: %+v", stale)
	}
	if stale.Error == "" {
		t.Fatal("stale 结果应保留错误原因")
	}
	if stale.Latest != "9.9.9" || stale.URL != hostWant {
		t.Fatalf("stale 应展示上次成功结果: %+v", stale)
	}
	if !stale.CanApply {
		t.Fatalf("stale 必须继承 CanApply=true，实得 %+v", stale)
	}
}

// Docker 等形态：能检查、能提示，但 can_apply 必须强制 false。
func TestPanelDisableSelfUpdate(t *testing.T) {
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" {
		t.Skip("宿主平台没有自更新实现，断言无区分度")
	}
	srv := platformManifestServer(t, multiPlatformManifest(true), "")
	isolateUpdateState(t, []string{srv.URL + "/latest.json"})

	p := New(Config{Version: "1.0.0", APIKey: "k", DisableSelfUpdate: true})
	res := p.CheckUpdate(context.Background(), true)
	if res.CanApply {
		t.Fatalf("DisableSelfUpdate 必须把 can_apply 压成 false: %+v", res)
	}
	if !res.Available || res.URL == "" {
		t.Fatalf("仍应提示有新版本并给出下载地址: %+v", res)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/panel/api/update/check?force=1", nil)
	p.handleUpdateCheck(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if v, ok := body["can_apply"]; ok && v == true {
		t.Fatalf("HTTP 响应 can_apply 必须为 false/缺省: %s", rec.Body.String())
	}
}

// ---------- betterManifest ----------

func TestBetterManifestPrefersBinaries(t *testing.T) {
	base := updateManifest{Version: "9.9.9", Generated: "2026-12-06T00:00:00Z"}
	withBins := base
	withBins.Binaries = multiPlatformManifest(true).Binaries

	if !betterManifest(withBins, base) {
		t.Fatal("同版本同时间戳时应优先带 binaries 的清单")
	}
	if betterManifest(base, withBins) {
		t.Fatal("不带 binaries 的清单不应胜出")
	}

	// notes 优先级高于 binaries。
	withNotes := base
	withNotes.Notes = "notes"
	if betterManifest(withNotes, withBins) != true {
		t.Fatal("有 notes 的清单应优先")
	}
	if betterManifest(withBins, withNotes) {
		t.Fatal("有 binaries 不应压过 notes")
	}

	// generated 优先级高于 binaries。
	newerGen := base
	newerGen.Generated = "2026-12-07T00:00:00Z"
	if betterManifest(newerGen, withBins) != true {
		t.Fatal("generated 更新的清单应优先")
	}

	// 版本号永远优先。
	newerVer := base
	newerVer.Version = "10.0.0"
	if !betterManifest(newerVer, withBins) {
		t.Fatal("更高版本必须优先，即使不带 binaries")
	}
}

// ---------- FetchForApplyForPlatform ----------

func TestFetchForApplyForPlatform(t *testing.T) {
	srv := platformManifestServer(t, multiPlatformManifest(true), "")
	isolateUpdateState(t, []string{srv.URL + "/latest.json"})

	cases := []struct {
		name, goos, goarch string
		wantURL            string
		wantErr            error
	}{
		{"windows", "windows", "amd64", msiURL, nil},
		{"windows other arch", "windows", "386", msiURL, nil},
		{"linux amd64", "linux", "amd64", linAmdURL, nil},
		{"linux arm64", "linux", "arm64", linArmURL, nil},
		{"linux missing", "linux", "386", "", selfupdate.ErrNoArtifact},
		{"darwin", "darwin", "arm64", "", selfupdate.ErrNotRunnable},
		{"plan9", "plan9", "amd64", "", selfupdate.ErrNotRunnable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			art, ver, err := FetchForApplyForPlatform(context.Background(), c.goos, c.goarch)
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("err=%v want %v", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("不应报错: %v", err)
			}
			if ver != "9.9.9" {
				t.Fatalf("version=%q want 9.9.9", ver)
			}
			if art.URL != c.wantURL {
				t.Fatalf("url=%q want %q", art.URL, c.wantURL)
			}
			if art.Name == "" || art.SHA256 == "" {
				t.Fatalf("产物字段不完整: %+v", art)
			}
		})
	}
}

func TestFetchForApplyForPlatformWindowsNoMSI(t *testing.T) {
	srv := platformManifestServer(t, multiPlatformManifest(false), "")
	isolateUpdateState(t, []string{srv.URL + "/latest.json"})
	if _, _, err := FetchForApplyForPlatform(context.Background(), "windows", "amd64"); !errors.Is(err, selfupdate.ErrNoMSI) {
		t.Fatalf("无 msi 段应返回 ErrNoMSI，实得 %v", err)
	}
}

// P2-4 回归：Linux 平台包缺 name 时，FetchForApply 必须 fail-closed 为 ErrNoArtifact，
// 而不是把不完整产物交给 ApplyBinary（后者会 ErrBadMSI -> HTTP 502）。
func TestFetchForApplyForPlatformLinuxMissingName(t *testing.T) {
	for _, name := range []string{"", "   "} {
		m := multiPlatformManifest(true)
		m.Binaries["linux/amd64"] = binArt(name, linAmdURL, linAmdSha, 222)
		srv := platformManifestServer(t, m, "")
		isolateUpdateState(t, []string{srv.URL + "/latest.json"})
		if _, _, err := FetchForApplyForPlatform(context.Background(), "linux", "amd64"); !errors.Is(err, selfupdate.ErrNoArtifact) {
			t.Fatalf("name=%q 应返回 ErrNoArtifact，实得 %v", name, err)
		}
	}
}

// ---------- handleUpdateApply 状态码 ----------

func TestHandleUpdateApplyLinuxErrorMapping(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantCode int
		wantSlug string
	}{
		{"no_artifact", selfupdate.ErrNoArtifact, http.StatusNotImplemented, "not_applicable"},
		{"bad_elf", fmt.Errorf("%w: 架构不匹配", selfupdate.ErrBadELF), http.StatusBadGateway, "bad_manifest"},
		{"bad_msi", selfupdate.ErrBadMSI, http.StatusBadGateway, "bad_manifest"},
		{"scheme", selfupdate.ErrScheme, http.StatusBadGateway, "bad_manifest"},
		{"no_msi", selfupdate.ErrNoMSI, http.StatusNotImplemented, "not_applicable"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			applyErr := c.err
			p := New(Config{Version: "test", APIKey: "k", ApplyUpdate: func(context.Context) (selfupdate.State, error) {
				return selfupdate.State{Stage: selfupdate.StageFailed}, applyErr
			}})
			rec, body := callUpdate(t, p, http.MethodPost, "/panel/api/update/apply")
			if rec.Code != c.wantCode {
				t.Fatalf("code=%d want %d (%s)", rec.Code, c.wantCode, rec.Body.String())
			}
			if body["code"] != c.wantSlug {
				t.Fatalf("code=%v want %v", body["code"], c.wantSlug)
			}
			if msg, _ := body["message"].(string); msg == "" {
				t.Fatal("必须带可读 message")
			}
		})
	}
}

// ---------- fillUpdateNotes 回退推导 ----------

func TestFillUpdateNotesFromArtifactURL(t *testing.T) {
	srv := platformManifestServer(t, updateManifest{Version: "9.9.9"}, "NOTES-FROM-ASSET")
	isolateUpdateState(t, []string{srv.URL + "/latest.json"})

	// 清单顶层 urls 为空（平台包清单的常见形态）→ 用选中产物地址推导说明资产。
	res := updateCheckResult{URL: srv.URL + "/wb2api-linux-amd64", Available: true}
	fillUpdateNotes(context.Background(), &res, updateManifest{Version: "9.9.9"})
	if res.Notes != "NOTES-FROM-ASSET" {
		t.Fatalf("应回退到产物同目录的 RELEASE-NOTES.md，实得 %q", res.Notes)
	}

	// 清单 notes 优先，不应发请求（这里以内容断言即可）。
	res2 := updateCheckResult{URL: srv.URL + "/wb2api-linux-amd64"}
	fillUpdateNotes(context.Background(), &res2, updateManifest{Version: "9.9.9", Notes: "INLINE"})
	if res2.Notes != "INLINE" {
		t.Fatalf("清单 notes 应优先，实得 %q", res2.Notes)
	}
}

func TestReleaseNotesURLFromArtifact(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"https://x.test/a/wb2api-linux-amd64", "https://x.test/a/" + releaseNotesAsset},
		{"https://x.test/", ""},
		{"no-slash", ""},
	}
	for _, c := range cases {
		if got := releaseNotesURLFromArtifact(c.in); got != c.want {
			t.Fatalf("releaseNotesURLFromArtifact(%q)=%q want %q", c.in, got, c.want)
		}
	}
}
