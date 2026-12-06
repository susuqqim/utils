package panel

// 更新检查（2026-10 重设计，用户需求）：
//   · 控制台左下角「检查更新」按钮 → GET /panel/api/update/check（本文件）
//   · 安装版（MSI）由网关进程自己通过 Windows 通知（托盘气泡）提示，不弹 cmd 窗口
//
// 关键约束：**全部在 Go 进程内用 net/http 完成**，不 spawn powershell/cmd ⇒ 不会闪出控制台窗口。
// 清单来源与安装包更新器保持一致：GitHub raw（susuqqim/utils）→ jsDelivr → Release 直连。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"workbuddy2api/internal/selfupdate"
)

// 清单文件名：稳定通道 latest.json；预览通道 preview.json（同一仓库 main 分支）。
const (
	ManifestStable  = "latest.json"
	ManifestPreview = "preview.json"
)

// ChannelStable / ChannelPreview 更新通道。
const (
	ChannelStable  = "stable"
	ChannelPreview = "preview"
)

// updateGhReleaseManifest GitHub Release 的 latest 清单地址（会再套代理前缀）。
const updateGhReleaseManifest = "https://github.com/susuqqim/utils/releases/latest/download/latest.json"

// CurrentChannel 返回当前更新通道：WB2A_UPDATE_CHANNEL=preview 才走预览通道，
// 其余（未设/写错）一律按 stable 处理 —— 预览通道必须显式开启，避免误吃预发布。
func CurrentChannel() string {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("WB2A_UPDATE_CHANNEL")), ChannelPreview) {
		return ChannelPreview
	}
	return ChannelStable
}

// manifestNameFor 返回该通道对应的清单文件名。
func manifestNameFor(channel string) string {
	if channel == ChannelPreview {
		return ManifestPreview
	}
	return ManifestStable
}

// manifestSourcesFor 构造该通道的候选源（直连 + Release 直连 + 代理前缀）。
// 预览通道不加 Release 直连：github 的 releases/latest 只指向最新**非预发布**，
// 预发布清单放 main 分支（raw / jsDelivr 可取），Release 里只放资产。
func manifestSourcesFor(channel string) []string {
	// 测试注入点：非空时完全替换候选源。测试允许触网，但更新检查要多源竞速 4s，
	// 用它把用例钉在本地 httptest 上，跑得快也不受外网抖动影响。
	if len(updateSourcesOverride) > 0 {
		return append([]string(nil), updateSourcesOverride...)
	}
	name := manifestNameFor(channel)
	out := make([]string, 0, 8)
	for _, tpl := range updateManifestSourceTemplates {
		out = append(out, fmt.Sprintf(tpl, name))
	}
	if channel != ChannelPreview {
		out = append(out, updateGhReleaseManifest)
	}
	// 自更新源覆盖：只认环境变量（面板不可改），供隔离测试/内网镜像。
	if base := strings.TrimSpace(os.Getenv("WB2A_UPDATE_BASE")); base != "" {
		if !strings.HasSuffix(base, "/") {
			base += "/"
		}
		out = append([]string{base + name}, out...)
	}
	for _, px := range updateManifestProxies {
		for _, u := range out[:len(out)] {
			if strings.HasPrefix(u, "https://github.com/") {
				out = append(out, px+u)
			}
		}
	}
	return out
}

// updateSourcesOverride 仅供测试：非空时替换清单候选源（生产恒为空）。
// 目的是让更新检查的用例快且稳定，不是禁止测试触网。
var updateSourcesOverride []string

// updateManifest 是 latest.json 的结构（与 scripts/update/*.ps1 一致）。
type updateManifest struct {
	Version string   `json:"version"`
	SHA256  string   `json:"sha256"`
	Size    int64    `json:"size"`
	URLs    []string `json:"urls"`
	// MSI 自更新段（2026-10-22 新增）：缺省时退化为"只提示 + 给下载链接"。
	MSI *selfupdate.MSI `json:"msi,omitempty"`
	// Binaries 各平台原生更新包（2026-11 新增）：键为 "goos/goarch"（如 linux/amd64）。
	// Windows 仍走 msi 段；Linux 原生二进制自更新从这里取下载地址与校验值。
	Binaries map[string]selfupdate.MSI `json:"binaries,omitempty"`
	// Notes 更新内容（可选）：发版时可直接写进 latest.json，省一次请求；
	// 缺省时面板会回退去拉同 Release 的 RELEASE-NOTES.md。
	Notes string `json:"notes,omitempty"`
	// Generated 清单生成时间（RFC3339）：同版本时用它判"哪份更新"。
	Generated string `json:"generated,omitempty"`
}

// updateCheckResult 是给面板的响应。
type updateCheckResult struct {
	Current   string `json:"current"`
	Latest    string `json:"latest"`
	Available bool   `json:"available"`
	URL       string `json:"url,omitempty"` // 新版本发布页/下载地址
	SHA256    string `json:"sha256,omitempty"`
	Size      int64  `json:"size,omitempty"`
	CheckedAt string `json:"checked_at"`
	Error     string `json:"error,omitempty"` // 取清单失败的原因（面板显示"检查失败"）

	// MSI 自更新（2026-10-22）：有 msi 段才能"一键更新"，否则面板只给下载链接。
	MSI      *selfupdate.MSI `json:"msi,omitempty"`
	CanApply bool            `json:"can_apply,omitempty"`

	// Channel 当前更新通道（stable / preview）；面板据此显示预览版徽标。
	Channel string `json:"channel,omitempty"`
	// Source 实际命中的清单源（并发竞速的胜出者），排障用。
	Source string `json:"source,omitempty"`
	// Stale=true：本次拉取失败，展示的是上一次成功结果（面板需提示"非实时"）。
	Stale bool `json:"stale,omitempty"`
	// Notes 更新内容（markdown 原文）：面板在弹窗里展示，便于升级前判断改了什么。
	Notes string `json:"notes,omitempty"`
}

// newUpdateTransport 构造更新检测专用 Transport。
// useProxy=false 时**显式直连**（Proxy=nil）：这是修「不开代理无法检查更新」的关键——
// http.Client{Transport:nil} 会继承 http.DefaultTransport，而它带 ProxyFromEnvironment，
// 机器上残留 HTTPS_PROXY 或注册表代理（即使代理进程没开）就会让所有源都走死代理。
// useProxy=true 时跟随系统代理，供「必须走代理才能出网」的环境回退。
func newUpdateTransport(useProxy bool) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if useProxy {
		tr.Proxy = http.ProxyFromEnvironment
	} else {
		tr.Proxy = nil
	}
	tr.DialContext = (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	tr.TLSHandshakeTimeout = 5 * time.Second
	tr.ResponseHeaderTimeout = 6 * time.Second
	tr.IdleConnTimeout = 30 * time.Second
	tr.MaxIdleConnsPerHost = 2
	return tr
}

var (
	// B10：清单源必须与 scripts/update/wb2api-update.ps1 **同序同集合**。
	// 此前 Go 侧只有 3 个直连源、没有代理前缀 ⇒ 裸连 GitHub 不通时面板"检查更新"
	// 失败，而同一台机器上的 updater 却能成功（实测：curl raw 失败 / updater OK）。
	// 通道无关的两个直连源（%s 处填清单文件名）。
	updateManifestSourceTemplates = []string{
		"https://raw.githubusercontent.com/susuqqim/utils/main/%s",
		"https://cdn.jsdelivr.net/gh/susuqqim/utils@main/%s",
		"https://gcore.jsdelivr.net/gh/susuqqim/utils@main/%s",
	}
	// 2026-10-24 实测（不带代理，每源 3 轮）：raw 3/3 1.8s、cdn.jsdelivr 3/3 2.8s、
	// gcore.jsdelivr 1/3、fastly/test1/github-release/ghproxy.net/mirror.ghproxy/ghfast.top/
	// raw.gitmirror 全部 0/3；gh-proxy.com 3/3 2.0s（唯一可用的 GitHub 代理前缀）。
	updateManifestProxies = []string{
		"https://gh-proxy.com/",
	}
	// 两套 Transport：**直连优先**，直连全失败才回退系统代理。
	// 根因（2026-10-24 审计）：http.Client{Transport:nil} 会用 http.DefaultTransport，
	// 而它带 ProxyFromEnvironment ⇒ 机器上残留 HTTPS_PROXY / 注册表代理（即使代理没开）
	// 会让所有源都走一个死代理，表现为「不开代理就检查不了更新」。
	updateDirectClient = &http.Client{Transport: newUpdateTransport(false), Timeout: 12 * time.Second}
	updateProxyClient  = &http.Client{Transport: newUpdateTransport(true), Timeout: 12 * time.Second}

	updateCacheMu sync.Mutex
	updateCache   updateCheckResult
	updateCacheAt time.Time
	// updateLastGood 是**最近一次成功**的检查结果（不受 5 分钟缓存窗口限制）。
	// 目的：网络临时不可用时，面板仍能显示"上次已知的最新版本"而不是一片空白。
	updateLastGood   updateCheckResult
	updateLastGoodAt time.Time
)

// leadingDigits 取字符串开头连续数字；无数字返回 0。
// 关键：本项目版本号形如 "1.11.9-panel"，后缀（-panel/-beta）不属于数值版本，
// 否则 versionNewer("1.11.9","1.11.9-panel") 会误判为"有更新"（QA 实测）。
func leadingDigits(s string) int {
	n := 0
	got := false
	for _, c := range s {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
		got = true
	}
	if !got {
		return 0
	}
	return n
}

// versionNewer 判断 a 是否比 b 新。
//
// 规则（语义化版本）：
//  1. 先按点比较数值段（1.11.24 < 1.11.25）；
//  2. 数值段相同再看预发布后缀：**带后缀的比不带后缀的旧**（1.11.24-preview.1 < 1.11.24）；
//  3. 两边都带后缀时逐段比较（preview.2 > preview.1，数字段按数值比）。
//
// 为什么要这么细：预览通道（preview.json）会给出 1.11.25-preview.1 这类版本号，
// 而稳定通道给 1.11.24；只比前导数字会把 1.11.24-preview.1 与 1.11.24 判成相等，
// 导致稳定版用户被误提示降级、或预览用户升不到同号稳定版。
func versionNewer(a, b string) bool { return compareVersion(a, b) > 0 }

// compareVersion 返回 -1/0/1。
func compareVersion(a, b string) int {
	ca, pa := splitPre(a)
	cb, pb := splitPre(b)
	va, vb := strings.Split(ca, "."), strings.Split(cb, ".")
	for i := 0; i < len(va) || i < len(vb); i++ {
		var na, nb int
		if i < len(va) {
			na = leadingDigits(va[i])
		}
		if i < len(vb) {
			nb = leadingDigits(vb[i])
		}
		if na != nb {
			if na > nb {
				return 1
			}
			return -1
		}
	}
	switch {
	case pa == "" && pb == "":
		return 0
	case pa == "":
		// a 无后缀；b 若是 -panel/-beta 这类**构建变体**后缀，视为同版；
		// 只有 -preview.N/-rc.N 这类才是「比正式版旧」的预发布。
		if !isPrereleaseSuffix(pb) {
			return 0
		}
		return 1
	case pb == "":
		if !isPrereleaseSuffix(pa) {
			return 0
		}
		return -1
	}
	ap, bp := isPrereleaseSuffix(pa), isPrereleaseSuffix(pb)
	switch {
	case !ap && !bp:
		return 0
	case ap && !bp:
		return -1
	case !ap && bp:
		return 1
	}
	return comparePre(pa, pb)
}

// isPrereleaseSuffix 判断后缀是否为**预发布**（比同号正式版旧）：
// preview / rc / alpha / beta。其它后缀（本项目惯用的 -panel）是构建变体，与正式版同序。
func isPrereleaseSuffix(pre string) bool {
	l := strings.ToLower(pre)
	for _, k := range []string{"preview", "rc", "alpha", "beta"} {
		if strings.HasPrefix(l, k) {
			return true
		}
	}
	return false
}

// splitPre 把 "1.11.24-preview.1" 拆成 ("1.11.24", "preview.1")。
func splitPre(v string) (core, pre string) {
	if i := strings.IndexByte(v, '-'); i >= 0 {
		return v[:i], v[i+1:]
	}
	return v, ""
}

// comparePre 比较两个预发布串（点分段：数字段按数值，其余按字典序）。
func comparePre(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		if i >= len(pa) {
			return -1
		}
		if i >= len(pb) {
			return 1
		}
		na, aNum := parseAllDigits(pa[i])
		nb, bNum := parseAllDigits(pb[i])
		if aNum && bNum {
			if na != nb {
				if na > nb {
					return 1
				}
				return -1
			}
			continue
		}
		if pa[i] != pb[i] {
			if pa[i] > pb[i] {
				return 1
			}
			return -1
		}
	}
	return 0
}

// parseAllDigits 判断整段是否纯数字。
func parseAllDigits(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}

// 更新内容（release notes）读取。
//
// 两级来源：
//  1. latest.json 里的 notes 字段（发版时写入，零额外请求）；
//  2. 同 Release 的 RELEASE-NOTES.md 资产（兼容旧清单 / 手写清单）。
//
// 读取失败一律降级为空串 —— 更新检查本身不能因为"说明读不到"而失败。
const (
	releaseNotesAsset = "RELEASE-NOTES.md"
	maxNotesBytes     = 64 << 10 // 64KB：足够放完整发版说明，又不至于被异常源打爆
)

// releaseNotesURL 由下载地址推导说明资产地址（.../wb2api-core.exe -> .../RELEASE-NOTES.md）。
// 同时兼容 gh-proxy 前缀形式，因为只是字符串替换。
func releaseNotesURL(urls []string) string {
	for _, u := range urls {
		if strings.Contains(u, "wb2api-core.exe") {
			return strings.Replace(u, "wb2api-core.exe", releaseNotesAsset, 1)
		}
	}
	return ""
}

// fetchReleaseNotes 拉一次说明原文；任何错误都返回空串（不抛错）。
func fetchReleaseNotes(ctx context.Context, client *http.Client, u string) string {
	if u == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return ""
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxNotesBytes+1))
	if err != nil {
		return ""
	}
	if len(b) > maxNotesBytes {
		b = b[:maxNotesBytes]
	}
	return strings.TrimSpace(string(b))
}

// fetchUpdateManifest 依次尝试各源；全部失败返回错误。
func fetchUpdateManifest(ctx context.Context) (updateManifest, string, error) {
	sources := manifestSourcesFor(CurrentChannel())
	// 第一轮：直连（并发拉取，4s 预算内取最高版本）。
	if m, u, ok := gatherManifest(ctx, sources, updateDirectClient, 4*time.Second); ok {
		return m, u, nil
	}
	// 第二轮：直连全失败 → 回退「系统代理」通道（预算 4s）。
	// 不判断环境变量：Windows 的代理常常只写在注册表（Go 的 ProxyFromEnvironment 读不到），
	// 而无代理时该通道等价于再直连一次，多一轮请求没有副作用。
	if m, u, ok := gatherManifest(ctx, sources, updateProxyClient, 4*time.Second); ok {
		return m, u, nil
	}
	return updateManifest{}, "", errUpdateManifestEmpty
}

// gatherManifest 并发拉取所有候选源，**在所有源完成或预算到期后取版本最高者**。
//
// 为什么不是「首个成功就返回」：2026-10-24 真实环境审计发现，jsDelivr 系
// （cdn/gcore）缓存明显滞后——发版后它仍返回上一个版本，而 GitHub Release 直连
// 已经是新版本。若谁先回用谁，面板就会显示旧版本（"已是最新"假象）。
// 因此这里等一个短窗口（预算 4s，典型 1~2s 内全部返回），在成功结果里按版本取最大。
func gatherManifest(ctx context.Context, sources []string, client *http.Client, budget time.Duration) (updateManifest, string, bool) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	type hit struct {
		m   updateManifest
		u   string
		err error
	}
	ch := make(chan hit, len(sources))
	for _, u := range sources {
		go func(u string) {
			m, err := fetchOneManifest(ctx, client, u)
			ch <- hit{m: m, u: u, err: err}
		}(u)
	}
	var best hit
	found := false
	for i := 0; i < len(sources); i++ {
		select {
		case r := <-ch:
			if r.err == nil && (!found || betterManifest(r.m, best.m)) {
				best, found = r, true
			}
		case <-ctx.Done():
			i = len(sources)
		}
	}
	if found {
		return best.m, best.u, true
	}
	return updateManifest{}, "", false
}

// betterManifest 决定并发竞速里该留哪一份清单。
//
// 只比版本号不够：发版后 raw/jsDelivr 可能仍返回**上一个构建**的清单，
// 版本号相同但 sha256/size 是旧的 —— 谁先回谁就赢，会让"立即更新"下到旧包
// 并因 sha256 不符失败（2026-11-04 第三轮审计 F1 实测）。
//
// 同版本时的次序：
//  1. 有 notes 的优于没有（新版清单才带发版说明）；
//  2. 再看 generated（RFC3339，字符串序即时间序）；
//  3. 最后看 Binaries：都相同则优先保留带平台包的那份（Linux 才能一键更新）。
func betterManifest(cand, cur updateManifest) bool {
	if c := compareVersion(cand.Version, cur.Version); c != 0 {
		return c > 0
	}
	if (cand.Notes != "") != (cur.Notes != "") {
		return cand.Notes != ""
	}
	if cand.Generated != cur.Generated {
		return cand.Generated > cur.Generated
	}
	if (len(cand.Binaries) > 0) != (len(cur.Binaries) > 0) {
		return len(cand.Binaries) > 0
	}
	return false
}

// fetchOneManifest 拉单个源并解析；空 version 视为失败。
func fetchOneManifest(ctx context.Context, client *http.Client, u string) (updateManifest, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return updateManifest{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return updateManifest{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return updateManifest{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	// 清单只有几百字节；限制 1MB 上限，避免异常源喂巨量 body 把内存打爆。
	var m updateManifest
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&m); err != nil {
		return updateManifest{}, err
	}
	if m.Version == "" {
		return updateManifest{}, errUpdateManifestEmpty
	}
	return m, nil
}

// firstURL 取清单里第一个下载地址（空切片返回空串）。
func firstURL(urls []string) string {
	if len(urls) > 0 {
		return urls[0]
	}
	return ""
}

// artifactValid 判定平台包条目是否可用于下载+校验。
//
// 必须与 selfupdate.validateMSI 的必填项保持一致（url/sha256/name）：这里只放行
// URL+SHA256 会把缺 name 的条目判成"可更新"，下载阶段又因 ErrBadMSI 失败
// （P2-4：检查页说有更新、点了却报错）。
func artifactValid(b selfupdate.MSI) bool {
	return strings.TrimSpace(b.Name) != "" &&
		strings.TrimSpace(b.URL) != "" &&
		strings.TrimSpace(b.SHA256) != ""
}

// selectPlatformArtifact 按目标平台挑选更新包：
//
//   - windows：保持既有行为 —— 地址优先顶层 urls[0]（空时回退 binaries["windows/goarch"]），
//     sha/size 优先顶层字段；只有清单带 msi 段才可以"一键更新"。
//   - linux：优先 binaries["linux/goarch"]（原生二进制自更新）；清单不含该平台项时
//     退回顶层字段（兼容旧清单与旧测试），只是 canApply=false。
//   - 其他平台：能读到 binaries 就透出其地址，但一律 canApply=false（没有自更新实现）。
//
// art 只在"确实可执行自更新"时非 nil：Windows 是 msi 段，Linux 是平台包副本。
func selectPlatformArtifact(m updateManifest, goos, goarch string) (art *selfupdate.MSI, urlStr, sha string, size int64, canApply bool) {
	switch goos {
	case "windows":
		b, ok := m.Binaries["windows/"+goarch]
		urlStr, sha, size = firstURL(m.URLs), m.SHA256, m.Size
		if ok {
			if urlStr == "" {
				urlStr = b.URL
			}
			if sha == "" {
				sha = b.SHA256
			}
			if size == 0 {
				size = b.Size
			}
		}
		if m.MSI != nil {
			art = m.MSI
		}
		return art, urlStr, sha, size, m.MSI != nil
	case "linux":
		if b, ok := m.Binaries["linux/"+goarch]; ok && artifactValid(b) {
			cp := b
			return &cp, cp.URL, cp.SHA256, cp.Size, true
		}
		return nil, firstURL(m.URLs), m.SHA256, m.Size, false
	default:
		if b, ok := m.Binaries[goos+"/"+goarch]; ok && artifactValid(b) {
			return nil, b.URL, b.SHA256, b.Size, false
		}
		return nil, firstURL(m.URLs), m.SHA256, m.Size, false
	}
}

// fillUpdateNotes 填充更新内容：优先用清单里的 notes，否则回退拉同 Release 的说明资产。
// 说明读取失败不影响检查结果（空串 = 面板不显示该区块）。
func fillUpdateNotes(ctx context.Context, res *updateCheckResult, m updateManifest) {
	res.Notes = strings.TrimSpace(m.Notes)
	if res.Notes != "" || !res.Available {
		return
	}
	noteURL := releaseNotesURL(m.URLs)
	if noteURL == "" {
		// 平台包清单（Linux 原生二进制）的 urls 可能为空：用实际选中的下载地址
		// 推导同目录的说明资产（.../wb2api-linux-amd64 -> .../RELEASE-NOTES.md）。
		noteURL = releaseNotesURLFromArtifact(res.URL)
	}
	if noteURL == "" {
		return
	}
	if res.Notes = fetchReleaseNotes(ctx, updateDirectClient, noteURL); res.Notes != "" {
		return
	}
	res.Notes = fetchReleaseNotes(ctx, updateProxyClient, noteURL)
}

// releaseNotesURLFromArtifact 把某下载地址最后一个 / 后的文件名替换为说明资产名。
func releaseNotesURLFromArtifact(u string) string {
	if u == "" {
		return ""
	}
	if i := strings.LastIndexByte(u, '/'); i >= 0 && i < len(u)-1 {
		return u[:i+1] + releaseNotesAsset
	}
	return ""
}

// CheckUpdateFor 供非面板入口（托盘启动自检）使用：不依赖 Panel 实例。
func CheckUpdateFor(ctx context.Context, current string, force bool) updateCheckResult {
	return CheckUpdateForPlatform(ctx, current, force, runtime.GOOS, runtime.GOARCH)
}

// CheckUpdateForPlatform 是带平台参数的更新检查：按 goos/goarch 选择更新包，
// 让跨平台用例可以在任意宿主上验证 Linux/Windows 的判定结果。
//
// 包级缓存只对**本机平台**读写：其它平台的结果若写进同一份缓存，会与本机检查
// 互相污染（同一进程里测三个平台时，谁后跑谁拿到别人的结论）。
func CheckUpdateForPlatform(ctx context.Context, current string, force bool, goos, goarch string) updateCheckResult {
	useCache := goos == runtime.GOOS && goarch == runtime.GOARCH
	if useCache {
		updateCacheMu.Lock()
		// B9：缓存必须绑定 current 版本。旧实现只看时间窗 ⇒ 刚更新完的 5 分钟内，
		// 面板仍用旧 current 的结果显示"可更新"（用户看到提示却已经是最新）。
		if !force && time.Since(updateCacheAt) < 5*time.Minute &&
			updateCache.CheckedAt != "" && updateCache.Current == current {
			cached := updateCache
			updateCacheMu.Unlock()
			return cached
		}
		updateCacheMu.Unlock()
	}

	res := updateCheckResult{Current: current, CheckedAt: time.Now().Format(time.RFC3339), Channel: CurrentChannel()}
	m, src, err := fetchUpdateManifest(ctx)
	if err != nil {
		res.Error = err.Error()
		// 失败兜底：有上一次成功结果就用它（标注 stale），避免面板"检查失败"一片空白。
		// 只对本机平台生效 —— 非本机平台读到的是别的平台的结论。
		if useCache {
			updateCacheMu.Lock()
			last := updateLastGood
			updateCacheMu.Unlock()
			if last.Latest != "" {
				res.Latest, res.SHA256, res.Size, res.URL = last.Latest, last.SHA256, last.Size, last.URL
				res.MSI, res.Source, res.Stale = last.MSI, last.Source, true
				res.Notes = last.Notes
				res.Available = versionNewer(res.Latest, current)
				// 必须继承上次的 CanApply：Linux 没有 msi 段，硬编码 res.MSI != nil
				// 会让离线兜底把"可一键更新"降级成"只能手动下载"。
				res.CanApply = last.CanApply
				res.Error = "检查失败，显示上次成功（" + updateLastGoodAt.Format("01-02 15:04") + "）：" + err.Error()
			}
		}
	} else {
		art, urlStr, sha, size, canApply := selectPlatformArtifact(m, goos, goarch)
		res.Latest = m.Version
		res.SHA256, res.Size, res.URL = sha, size, urlStr
		res.Available = versionNewer(m.Version, current)
		// Windows 保持 res.msi 透出（面板据此显示"一键更新"）；其它平台没有 msi 段。
		if goos == "windows" {
			res.MSI = art
		}
		res.CanApply = canApply
		res.Source = src
		fillUpdateNotes(ctx, &res, m)
		if useCache {
			updateCacheMu.Lock()
			updateLastGood, updateLastGoodAt = res, time.Now()
			updateCacheMu.Unlock()
		}
	}
	if useCache {
		updateCacheMu.Lock()
		updateCache, updateCacheAt = res, time.Now()
		updateCacheMu.Unlock()
	}
	return res
}

// CheckUpdate 是面板实例的入口（用其 Version 作为当前版本）。
func (p *Panel) CheckUpdate(ctx context.Context, force bool) updateCheckResult {
	res := CheckUpdateFor(ctx, p.cfg.Version, force)
	if p.cfg.DisableSelfUpdate {
		// Docker 等形态：能检查、能提示、能给下载地址，但点"立即更新"必然失败。
		res.CanApply = false
	}
	return res
}

// handleUpdateCheck：GET /panel/api/update/check[?force=1]
func (p *Panel) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("force") == "1"
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	writeJSON(w, http.StatusOK, p.CheckUpdate(ctx, force))
}

var errUpdateManifestEmpty = errors.New("update manifest: 清单为空或缺少 version")

// ErrUpdateInFlight 由 main 在"有在途请求"时返回：面板把它映射成 409，
// 提示用户稍后再更新（更新会重启网关，不能打断正在跑的对话）。
var ErrUpdateInFlight = errors.New("有请求正在处理中，请稍后再更新（会重启网关）")

// FetchForApply 为"立即更新"**强制**拉一次最新清单（不走 5 分钟缓存），
// 返回 msi 段与目标版本 —— 避免用户点了更新却拿到缓存里的旧包地址。
func FetchForApply(ctx context.Context) (selfupdate.MSI, string, error) {
	return FetchForApplyForPlatform(ctx, runtime.GOOS, runtime.GOARCH)
}

// FetchForApplyForPlatform 按目标平台取更新包：
//
//   - windows：取 msi 段（缺省 = ErrNoMSI，保持既有语义）。
//   - linux：取 binaries["linux/goarch"]（缺失/字段不全 = ErrNoArtifact）。
//   - 其他平台：ErrNotRunnable（没有自更新实现）。
func FetchForApplyForPlatform(ctx context.Context, goos, goarch string) (selfupdate.MSI, string, error) {
	m, _, err := fetchUpdateManifest(ctx)
	if err != nil {
		return selfupdate.MSI{}, "", err
	}
	switch goos {
	case "windows":
		if m.MSI == nil {
			return selfupdate.MSI{}, m.Version, selfupdate.ErrNoMSI
		}
		return *m.MSI, m.Version, nil
	case "linux":
		b, ok := m.Binaries["linux/"+goarch]
		if !ok || !artifactValid(b) {
			return selfupdate.MSI{}, m.Version, selfupdate.ErrNoArtifact
		}
		return b, m.Version, nil
	default:
		return selfupdate.MSI{}, m.Version, selfupdate.ErrNotRunnable
	}
}

// handleUpdateProgress：GET /panel/api/update/progress
func (p *Panel) handleUpdateProgress(w http.ResponseWriter, r *http.Request) {
	if p.cfg.UpdateProgress == nil {
		writeJSON(w, http.StatusOK, selfupdate.State{Stage: selfupdate.StageIdle})
		return
	}
	writeJSON(w, http.StatusOK, p.cfg.UpdateProgress())
}

// handleUpdateApply：POST /panel/api/update/apply
//
// 语义：成功即代表**已派生安装程序**（Windows：msiexec；Linux：原地替换 + ExecSelf），
// 网关随后退出/换代，由新版本接管；面板此时会断连，重连后读 /update/progress 续显
// （状态已落盘）。
func (p *Panel) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	if p.cfg.ApplyUpdate == nil {
		const msg = "当前形态不支持程序内自更新（Docker 请拉新镜像；仅支持 Windows MSI 与 Linux 原生二进制）"
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"code": "not_applicable", "error": msg, "message": msg,
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	defer cancel()
	st, err := p.cfg.ApplyUpdate(ctx)
	if err != nil {
		code, raw := http.StatusBadRequest, "update_failed"
		switch {
		case errors.Is(err, selfupdate.ErrBusy), errors.Is(err, ErrUpdateInFlight):
			code, raw = http.StatusConflict, "update_busy"
		case errors.Is(err, selfupdate.ErrNoMSI), errors.Is(err, selfupdate.ErrNoArtifact),
			errors.Is(err, selfupdate.ErrNotRunnable):
			// ErrNoArtifact：Linux 清单里没有本机平台的包 —— 与"该形态不支持"同义。
			code, raw = http.StatusNotImplemented, "not_applicable"
		case errors.Is(err, selfupdate.ErrBadELF):
			// 下载物不是本架构的 ELF（错误页/别架构二进制）：清单/资产有问题。
			code, raw = http.StatusBadGateway, "bad_manifest"
		case errors.Is(err, selfupdate.ErrScheme), errors.Is(err, selfupdate.ErrBadMSI):
			code, raw = http.StatusBadGateway, "bad_manifest"
		}
		writeJSON(w, code, map[string]any{"code": raw, "message": err.Error(), "error": err.Error(), "state": st})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": st.To, "state": st})
}

// VersionNewer 导出给 main 装配用（与面板徽标/更新检查同一套版本语义）。
func VersionNewer(a, b string) bool { return versionNewer(a, b) }
