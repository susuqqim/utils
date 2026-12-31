// device_token.go X-Device-Token 的多层解析、按号隔离目录读取与内存推送槽。
//
// 解析优先级（账号级独立身份始终优先于全局兜底，避免多号强关联）：
//  1. 按号内存推送槽（PUT /panel/api/accounts/{uid}/device_token，仅内存，支持 TTL）
//  2. 按号目录文件（当 DeviceTokenFile 指向目录时，读 <dir>/<uid>.txt 或 <dir>/<uid>，30s 缓存）
//  3. 账号凭证文件内置 device_token（auth.Auth.DeviceToken；若非空但非法/超长则直接忽略，不回退到全局）
//  4. 全局内存推送槽（PUT /panel/api/device_token）
//  5. 全局配置 upstream.device_token
//  6. 全局文件（DeviceTokenFile 单文件，或目录模式下的 <dir>/default.txt）
//
// 国际版（global realm）默认不注入全局共享层（4–6），避免多国际号共享同一设备指纹；
// 显式开启 DeviceTokenIntl 后才放行全局层（按号独立层 1–3 始终生效）。
package upstream

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"workbuddy2api/internal/auth"
)

var errDeviceTokenTooLarge = errors.New("device token file too large")

// deviceTokenFileTTL 单文件兜底缓存 TTL。
const deviceTokenFileTTL = 5 * time.Minute

// deviceTokenDirFileTTL 按号目录文件缓存 TTL（外部按号供给器更新更快）。
const deviceTokenDirFileTTL = 30 * time.Second

// DeviceTokenMaxLen 允许的最大设备令牌字节数（128 KiB，兼容 Windows 5.13.2+ 28–38 KB 全量 v3 令牌）。
const DeviceTokenMaxLen = 128 << 10

const deviceTokenFileMaxLen = DeviceTokenMaxLen

type pushedDeviceToken struct {
	token     string
	updatedAt time.Time
	expiresAt time.Time // zero = no hard expiry
}

func (p *pushedDeviceToken) active(now time.Time) bool {
	if p == nil || p.token == "" {
		return false
	}
	return p.expiresAt.IsZero() || now.Before(p.expiresAt)
}

// deviceTokenFileCache 缓存单文件 device token 读取结果（保留字段名供现有测试复位）。
type deviceTokenFileCache struct {
	mu      sync.Mutex
	path    string
	token   string
	readAt  time.Time
	lastErr error
}

type dirTokenEntry struct {
	token   string
	readAt  time.Time
	lastErr error
	exists  bool
}

var dtFileCache = &deviceTokenFileCache{}

var dtDirCache = struct {
	mu      sync.Mutex
	entries map[string]dirTokenEntry
}{entries: map[string]dirTokenEntry{}}

// ValidDeviceToken 校验设备令牌是否非空、不超上限且全为可见 ASCII（33..126）。
func ValidDeviceToken(value string) bool {
	if value == "" || len(value) > DeviceTokenMaxLen {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 33 || value[i] > 126 {
			return false
		}
	}
	return true
}

func safeDeviceUID(uid string) bool {
	if uid == "" || len(uid) > 64 {
		return false
	}
	for i := 0; i < len(uid); i++ {
		c := uid[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

// readDeviceTokenFile 读取并缓存单文件 device token；5 分钟内复用上次结果。
func readDeviceTokenFile(path string) string {
	if path == "" {
		return ""
	}
	dtFileCache.mu.Lock()
	defer dtFileCache.mu.Unlock()
	if path == dtFileCache.path && time.Since(dtFileCache.readAt) < deviceTokenFileTTL {
		return dtFileCache.token
	}
	dtFileCache.path = path
	tok, err := readTrimmedFile(path, deviceTokenFileMaxLen)
	if err != nil {
		dtFileCache.token = ""
		dtFileCache.lastErr = err
		dtFileCache.readAt = time.Now()
		return ""
	}
	dtFileCache.token = tok
	dtFileCache.lastErr = nil
	dtFileCache.readAt = time.Now()
	return tok
}

func readDirTokenFile(path string) (token string, exists bool, err error) {
	now := time.Now()
	dtDirCache.mu.Lock()
	if ent, ok := dtDirCache.entries[path]; ok && now.Sub(ent.readAt) < deviceTokenDirFileTTL {
		dtDirCache.mu.Unlock()
		return ent.token, ent.exists, ent.lastErr
	}
	dtDirCache.mu.Unlock()

	tok, rerr := readTrimmedFile(path, deviceTokenFileMaxLen)
	ex := true
	if errors.Is(rerr, os.ErrNotExist) {
		ex = false
		rerr = nil
		tok = ""
	}
	ent := dirTokenEntry{token: tok, readAt: now, lastErr: rerr, exists: ex}
	dtDirCache.mu.Lock()
	if dtDirCache.entries == nil {
		dtDirCache.entries = map[string]dirTokenEntry{}
	}
	if len(dtDirCache.entries) > 512 {
		for k, v := range dtDirCache.entries {
			if now.Sub(v.readAt) >= deviceTokenDirFileTTL {
				delete(dtDirCache.entries, k)
			}
		}
	}
	dtDirCache.entries[path] = ent
	dtDirCache.mu.Unlock()
	return tok, ex, rerr
}

func isDirPath(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// readTrimmedFile 读文件并 trim 首尾空白，超过 maxLen 返回错误（拒绝过长内容）。
func readTrimmedFile(path string, maxLen int) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.Size() > int64(maxLen) {
		return "", errDeviceTokenTooLarge
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("device credential is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, int64(maxLen)+1))
	if len(raw) > maxLen {
		return "", errDeviceTokenTooLarge
	}
	if err != nil {
		return "", err
	}
	return strings.Trim(string(raw), " \t\n\r"), nil
}

// Validate every configured source with the same limits. Invalid account
// credentials must not fall through to a different identity.
func checkedDeviceValue(value, origin string) (string, string) {
	if len(value) > deviceTokenFileMaxLen {
		return "", origin + " · 超长，已忽略"
	}
	if value == "" {
		return "", origin + " · 空值"
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 33 || value[i] > 126 {
			return "", origin + " · 格式异常，已忽略"
		}
	}
	return value, origin + " · 格式正常"
}

// SetDeviceTokenIntl 热切换国际版是否允许使用全局共享设备令牌。
func (c *Client) SetDeviceTokenIntl(enabled bool) {
	if c == nil {
		return
	}
	c.DeviceTokenIntl.Store(enabled)
}

// DeviceTokenIntlEnabled 报告国际版是否允许使用全局共享设备令牌。
func (c *Client) DeviceTokenIntlEnabled() bool {
	return c != nil && c.DeviceTokenIntl.Load()
}

// PutDeviceToken 写入进程内设备令牌推送槽（不落盘）。uid=="" 写全局槽，非空写按号独立槽。
func (c *Client) PutDeviceToken(uid, token string, ttl time.Duration) error {
	if c == nil {
		return fmt.Errorf("nil client")
	}
	if uid != "" && !safeDeviceUID(uid) {
		return fmt.Errorf("invalid uid")
	}
	tok := strings.Trim(token, " \t\n\r")
	if tok == "" {
		return fmt.Errorf("empty device token")
	}
	if len(tok) > DeviceTokenMaxLen {
		return fmt.Errorf("device token too large (max %d bytes)", DeviceTokenMaxLen)
	}
	if !ValidDeviceToken(tok) {
		return fmt.Errorf("device token must contain only visible ASCII characters")
	}
	now := time.Now()
	entry := &pushedDeviceToken{token: tok, updatedAt: now}
	if ttl > 0 {
		entry.expiresAt = now.Add(ttl)
	}
	c.dtMu.Lock()
	defer c.dtMu.Unlock()
	if uid == "" {
		c.dtGlobal = entry
		return nil
	}
	if c.dtByUID == nil {
		c.dtByUID = map[string]*pushedDeviceToken{}
	}
	c.dtByUID[uid] = entry
	return nil
}

// ClearDeviceToken 清空推送槽：uid 非空时仅清该号；uid=="" 且 all==true 时清全局+全部按号。
func (c *Client) ClearDeviceToken(uid string, all bool) {
	if c == nil {
		return
	}
	c.dtMu.Lock()
	defer c.dtMu.Unlock()
	if uid != "" {
		delete(c.dtByUID, uid)
		return
	}
	c.dtGlobal = nil
	if all {
		c.dtByUID = nil
	}
}

// RefreshDeviceTokenCache 立即清文件缓存并淘汰已过期的内存推送槽。
func (c *Client) RefreshDeviceTokenCache() {
	dtFileCache.mu.Lock()
	dtFileCache.readAt = time.Time{}
	dtFileCache.mu.Unlock()

	dtDirCache.mu.Lock()
	dtDirCache.entries = map[string]dirTokenEntry{}
	dtDirCache.mu.Unlock()

	if c == nil {
		return
	}
	now := time.Now()
	c.dtMu.Lock()
	defer c.dtMu.Unlock()
	if c.dtGlobal != nil && !c.dtGlobal.active(now) {
		c.dtGlobal = nil
	}
	for uid, ent := range c.dtByUID {
		if !ent.active(now) {
			delete(c.dtByUID, uid)
		}
	}
}

func (c *Client) pushedToken(uid string) (string, bool) {
	if c == nil {
		return "", false
	}
	now := time.Now()
	c.dtMu.RLock()
	defer c.dtMu.RUnlock()
	if uid != "" {
		if ent := c.dtByUID[uid]; ent.active(now) {
			return ent.token, true
		}
		return "", false
	}
	if c.dtGlobal.active(now) {
		return c.dtGlobal.token, true
	}
	return "", false
}

func (c *Client) readPerAccountDirToken(uid string, inspect bool) (value, label string, found bool) {
	if c == nil || c.DeviceTokenFile == "" || !safeDeviceUID(uid) {
		return "", "", false
	}
	if inspect {
		dtDirCache.mu.Lock()
		for _, cand := range []string{filepath.Join(c.DeviceTokenFile, uid+".txt"), filepath.Join(c.DeviceTokenFile, uid)} {
			if ent, ok := dtDirCache.entries[cand]; ok && ent.exists && time.Since(ent.readAt) < deviceTokenDirFileTTL {
				dtDirCache.mu.Unlock()
				if errors.Is(ent.lastErr, errDeviceTokenTooLarge) {
					return "", "按号文件 · 超长，已忽略", true
				}
				if ent.lastErr != nil {
					return "", "按号文件 · 读取失败", true
				}
				v, l := checkedDeviceValue(ent.token, "按号文件")
				return v, l, true
			}
		}
		dtDirCache.mu.Unlock()
		return "", "", false
	}
	if !isDirPath(c.DeviceTokenFile) {
		return "", "", false
	}
	for _, cand := range []string{filepath.Join(c.DeviceTokenFile, uid+".txt"), filepath.Join(c.DeviceTokenFile, uid)} {
		tok, exists, err := readDirTokenFile(cand)
		if !exists {
			continue
		}
		if errors.Is(err, errDeviceTokenTooLarge) {
			return "", "按号文件 · 超长，已忽略", true
		}
		if err != nil {
			return "", "按号文件 · 读取失败", true
		}
		v, l := checkedDeviceValue(tok, "按号文件")
		return v, l, true
	}
	return "", "", false
}

// A diagnostic read never opens files or contacts the provider.
func (c *Client) deviceValue(a *auth.Auth, inspect bool) (string, string) {
	// 1–3: Per-account isolated sources (always preferred over shared global slots).
	if a != nil {
		if c != nil && a.UID != "" {
			if tok, ok := c.pushedToken(a.UID); ok {
				return checkedDeviceValue(tok, "按号推送")
			}
			if val, lbl, found := c.readPerAccountDirToken(a.UID, inspect); found {
				return val, lbl
			}
		}
		if token := a.DeviceTokenValue(); token != "" {
			return checkedDeviceValue(token, "账号")
		}
	}
	if c == nil {
		return "", "未配置"
	}

	// Global realm guard: never share a global device token across international accounts
	// unless explicitly opted in.
	isGlobal := a != nil && a.IsGlobal()
	if isGlobal && !c.DeviceTokenIntlEnabled() {
		if _, ok := c.pushedToken(""); ok || c.DeviceToken != "" || c.DeviceTokenFile != "" {
			return "", "国际版默认跳过全局"
		}
		return "", "未配置"
	}

	// 4: Global memory push slot.
	if tok, ok := c.pushedToken(""); ok {
		return checkedDeviceValue(tok, "全局推送")
	}
	// 5: Global static config token.
	if c.DeviceToken != "" {
		return checkedDeviceValue(c.DeviceToken, "配置")
	}
	// 6: Global file (single file or directory default.txt).
	if c.DeviceTokenFile == "" {
		return "", "未配置"
	}
	if !inspect {
		if isDirPath(c.DeviceTokenFile) {
			defPath := filepath.Join(c.DeviceTokenFile, "default.txt")
			tok, exists, err := readDirTokenFile(defPath)
			if !exists {
				return "", "目录 · 按号模式"
			}
			if errors.Is(err, errDeviceTokenTooLarge) {
				return "", "默认文件 · 超长，已忽略"
			}
			if err != nil {
				return "", "默认文件 · 读取失败"
			}
			return checkedDeviceValue(tok, "默认文件")
		}
		return checkedDeviceValue(readDeviceTokenFile(c.DeviceTokenFile), "文件")
	}
	// Read-only diagnostic inspection (no disk I/O).
	dtDirCache.mu.Lock()
	defPath := filepath.Join(c.DeviceTokenFile, "default.txt")
	if ent, ok := dtDirCache.entries[defPath]; ok && time.Since(ent.readAt) < deviceTokenDirFileTTL {
		dtDirCache.mu.Unlock()
		if !ent.exists {
			return "", "目录 · 按号模式"
		}
		if errors.Is(ent.lastErr, errDeviceTokenTooLarge) {
			return "", "默认文件 · 超长，已忽略"
		}
		if ent.lastErr != nil {
			return "", "默认文件 · 读取失败"
		}
		return checkedDeviceValue(ent.token, "默认文件")
	}
	dtDirCache.mu.Unlock()

	dtFileCache.mu.Lock()
	defer dtFileCache.mu.Unlock()
	if dtFileCache.path != c.DeviceTokenFile || time.Since(dtFileCache.readAt) >= deviceTokenFileTTL {
		return "", "文件 · 待读取"
	}
	if errors.Is(dtFileCache.lastErr, errDeviceTokenTooLarge) {
		return "", "文件 · 超长，已忽略"
	}
	if dtFileCache.lastErr != nil {
		return "", "文件 · 读取失败"
	}
	return checkedDeviceValue(dtFileCache.token, "文件")
}

// LoginDeviceToken 返回 OAuth 登录阶段（auth/state 与 auth/token）可用的外部设备令牌。
// 国际版登录默认不发（需显式开启 DeviceTokenIntl）；无配置时返回空串不注入。
func (c *Client) LoginDeviceToken(realm string) string {
	if c == nil {
		return ""
	}
	if strings.EqualFold(strings.TrimSpace(realm), "global") && !c.DeviceTokenIntlEnabled() {
		return ""
	}
	if tok, ok := c.pushedToken(""); ok {
		v, _ := checkedDeviceValue(tok, "全局推送")
		return v
	}
	if c.DeviceToken != "" {
		v, _ := checkedDeviceValue(c.DeviceToken, "配置")
		return v
	}
	if c.DeviceTokenFile == "" {
		return ""
	}
	if isDirPath(c.DeviceTokenFile) {
		tok, exists, err := readDirTokenFile(filepath.Join(c.DeviceTokenFile, "default.txt"))
		if !exists || err != nil {
			return ""
		}
		v, _ := checkedDeviceValue(tok, "默认文件")
		return v
	}
	v, _ := checkedDeviceValue(readDeviceTokenFile(c.DeviceTokenFile), "文件")
	return v
}

// DeviceStatus only returns fixed labels. It does not assert server acceptance.
func (c *Client) DeviceStatus(a *auth.Auth) string {
	_, label := c.deviceValue(a, true)
	return label
}

// DeviceTokenStatusView 脱敏的设备令牌配置与内存推送状态（绝不包含令牌原文）。
type DeviceTokenStatusView struct {
	MaxBytes            int    `json:"max_bytes"`
	IntlEnabled         bool   `json:"intl_enabled"`
	ConfigTokenSet      bool   `json:"config_token_set"`
	FileConfigured      bool   `json:"file_configured"`
	FileMode            string `json:"file_mode"` // "none" | "file" | "dir" | "missing"
	GlobalPushActive    bool   `json:"global_push_active"`
	GlobalPushLen       int    `json:"global_push_len"`
	GlobalPushUpdatedAt int64  `json:"global_push_updated_at"`
	GlobalPushExpiresAt int64  `json:"global_push_expires_at"`
	AccountPushCount    int    `json:"account_push_count"`
}

// DeviceTokenStatus 返回全局与按号推送槽的脱敏状态，供 GET /panel/api/device_token 展示。
func (c *Client) DeviceTokenStatus() DeviceTokenStatusView {
	v := DeviceTokenStatusView{
		MaxBytes: DeviceTokenMaxLen,
		FileMode: "none",
	}
	if c == nil {
		return v
	}
	v.IntlEnabled = c.DeviceTokenIntlEnabled()
	v.ConfigTokenSet = c.DeviceToken != ""
	if c.DeviceTokenFile != "" {
		v.FileConfigured = true
		if info, err := os.Stat(c.DeviceTokenFile); err == nil {
			if info.IsDir() {
				v.FileMode = "dir"
			} else {
				v.FileMode = "file"
			}
		} else {
			v.FileMode = "missing"
		}
	}
	now := time.Now()
	c.dtMu.RLock()
	defer c.dtMu.RUnlock()
	if c.dtGlobal.active(now) {
		v.GlobalPushActive = true
		v.GlobalPushLen = len(c.dtGlobal.token)
		v.GlobalPushUpdatedAt = c.dtGlobal.updatedAt.Unix()
		if !c.dtGlobal.expiresAt.IsZero() {
			v.GlobalPushExpiresAt = c.dtGlobal.expiresAt.Unix()
		}
	}
	for _, ent := range c.dtByUID {
		if ent.active(now) {
			v.AccountPushCount++
		}
	}
	return v
}
