//go:build windows

package selfupdate

// ExecSelf 在 Windows 上不可用：Windows 无法原地替换运行中的 exe 镜像，
// 原生自更新走 MSI 路径（SpawnMSI 派生 msiexec 完成安装）。
func ExecSelf(exePath string, args []string) error { return ErrNotRunnable }
