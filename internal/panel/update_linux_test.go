//go:build linux

package panel

// Linux 宿主专属断言（QA 第一轮，2026-12-06）。
//
// 注意：Go 工具链把 *_linux_test.go 当作 GOOS 约束文件，在非 Linux 宿主上会被
// 整份忽略（go list 的 IgnoredGoFiles 可见）。因此**跨平台**的完整用例放在
// update_platform_test.go（任何宿主都执行），这里只保留"必须在 Linux 上验证"
// 的默认路径断言，避免 Windows 门禁静默漏跑核心覆盖。

import (
	"context"
	"errors"
	"runtime"
	"testing"

	"workbuddy2api/internal/selfupdate"
)

// 在本机 Linux 上，默认入口 CheckUpdateFor 必须选到 linux/<goarch> 产物。
func TestCheckUpdateForLinuxHostSelectsNativeArtifact(t *testing.T) {
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skipf("linux/%s 没有随包产物", runtime.GOARCH)
	}
	wantURL, wantSha, wantSize := linAmdURL, linAmdSha, int64(222)
	if runtime.GOARCH == "arm64" {
		wantURL, wantSha, wantSize = linArmURL, linArmSha, 333
	}

	srv := platformManifestServer(t, multiPlatformManifest(true), "")
	isolateUpdateState(t, []string{srv.URL + "/latest.json"})

	res := CheckUpdateFor(context.Background(), "1.0.0", true)
	if res.Error != "" {
		t.Fatalf("不应报错: %s", res.Error)
	}
	if res.URL != wantURL || res.SHA256 != wantSha || res.Size != wantSize {
		t.Fatalf("linux 默认产物不符: url=%q sha=%q size=%d", res.URL, res.SHA256, res.Size)
	}
	if !res.CanApply {
		t.Fatalf("Linux 原生二进制应可一键更新: %+v", res)
	}
	if res.MSI != nil {
		t.Fatalf("Linux 结果不应带 msi 段: %+v", res.MSI)
	}
}

// "立即更新"路径在本机 Linux 上必须取到原生二进制（而不是 msi / 顶层 exe）。
func TestFetchForApplyForPlatformLinuxHost(t *testing.T) {
	srv := platformManifestServer(t, multiPlatformManifest(true), "")
	isolateUpdateState(t, []string{srv.URL + "/latest.json"})

	art, ver, err := FetchForApplyForPlatform(context.Background(), runtime.GOOS, runtime.GOARCH)
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
		if err != nil {
			t.Fatalf("应取到本机产物: %v", err)
		}
		if ver != "9.9.9" {
			t.Fatalf("version=%q want 9.9.9", ver)
		}
		wantURL := linAmdURL
		if runtime.GOARCH == "arm64" {
			wantURL = linArmURL
		}
		if art.URL != wantURL {
			t.Fatalf("url=%q want %q", art.URL, wantURL)
		}
		if art.Name == "" || art.SHA256 == "" {
			t.Fatalf("产物字段不完整: %+v", art)
		}
		return
	}
	// 其他 Linux 架构：清单没有对应包，必须 fail-closed。
	if !errors.Is(err, selfupdate.ErrNoArtifact) {
		t.Fatalf("linux/%s 应返回 ErrNoArtifact，实得 %v", runtime.GOARCH, err)
	}
}
