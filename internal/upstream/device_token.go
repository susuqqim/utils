// device_token.go X-Device-Token 的文件兜底读取（与桌面端共用状态文件）。
//
// 容器内无桌面端 Turing Shield SDK，无法像 Python fork（xiaofan6ya/converter.py）那样
// 现取 token。这里提供另一条路径：宿主把桌面端生成的 device token 落 /app/data/device_token
// （或任意挂载路径），网关定期读取注入。读取频率限 5 分钟一次缓存，>128 KiB 或读失败则忽略
// （优雅降级不注入，不影响主流程）。
package upstream

import (
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"workbuddy2api/internal/auth"
)

var errDeviceTokenTooLarge = errors.New("device token file too large")

// deviceTokenFile 文件读取缓存 TTL（秒）。桌面端 SDK 自身也有缓存，这里再兜一层
// 避免每次出站请求都 stat+read 文件。
const deviceTokenFileTTL = 5 * time.Minute

// Limit the input before reading it into memory. Never send partial credentials.
const deviceTokenFileMaxLen = 128 << 10

// deviceTokenFileCache 缓存 device token 文件读取结果（path → token+读取时刻）。
type deviceTokenFileCache struct {
	mu      sync.Mutex
	path    string
	token   string
	readAt  time.Time
	lastErr error
}

var dtFileCache = &deviceTokenFileCache{}

// readDeviceTokenFile 读取并缓存 device token 文件；5 分钟内复用上次结果。
// 返回空串表示无可用 token（文件未配置 / 读失败 / 内容过长 / 空白）。
func readDeviceTokenFile(path string) string {
	if path == "" {
		return ""
	}
	// 快路径：缓存命中且未过期，直接返回（不持锁读返回值，仅判读时间）。
	dtFileCache.mu.Lock()
	defer dtFileCache.mu.Unlock()
	if path == dtFileCache.path && time.Since(dtFileCache.readAt) < deviceTokenFileTTL {
		return dtFileCache.token
	}
	// 缓存未命中或过期：重新读文件。
	dtFileCache.path = path
	tok, err := readTrimmedFile(path, deviceTokenFileMaxLen)
	if err != nil {
		// 读失败：清空缓存 token，避免注入过期/错误的值。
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

// A diagnostic read never opens files or contacts the provider.
func (c *Client) deviceValue(a *auth.Auth, inspect bool) (string, string) {
	if a != nil {
		a.Lock()
		token := a.DeviceToken
		a.Unlock()
		if token != "" {
			return checkedDeviceValue(token, "账号")
		}
	}
	if c == nil {
		return "", "未配置"
	}
	if c.DeviceToken != "" {
		return checkedDeviceValue(c.DeviceToken, "配置")
	}
	if c.DeviceTokenFile == "" {
		return "", "未配置"
	}
	if !inspect {
		return checkedDeviceValue(readDeviceTokenFile(c.DeviceTokenFile), "文件")
	}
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

// DeviceStatus only returns fixed labels. It does not assert server acceptance.
func (c *Client) DeviceStatus(a *auth.Auth) string {
	_, label := c.deviceValue(a, true)
	return label
}
