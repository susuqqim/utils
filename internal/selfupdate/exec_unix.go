//go:build !windows

package selfupdate

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// ExecSelf 用 syscall.Exec 原地替换当前进程镜像：pid 不变、不 fork，
// 由新二进制以同样的环境变量接管（systemd 下也不会让服务退出）。
func ExecSelf(exePath string, args []string) error {
	if exePath == "" {
		return errors.New("selfupdate: 可执行文件路径为空")
	}
	if r, err := filepath.EvalSymlinks(exePath); err == nil && r != "" {
		exePath = r
	}
	if len(args) == 0 {
		args = []string{exePath}
	}
	return syscall.Exec(exePath, args, os.Environ())
}
