package selfupdate

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ReplaceBinary 用 newPath 原子替换 targetPath，替换前把原文件备份为
// targetPath + ".bak"。
//
// 关键点：
//   - 先解析软链接，替换的是真实文件而不是链接本身（systemd/包管理器常见布局）；
//   - 备份与暂存都写同目录下的 .tmp，Chmod → Sync → Close 后再 os.Rename，
//     保证 rename 只在数据已落盘时发生，且同文件系统内原子；
//   - 任一步失败只清理 .tmp，绝不动原文件。
//
// 返回的 backupPath 为空表示替换前 targetPath 不存在（首次落地），
// 此时无需回滚。
func ReplaceBinary(newPath, targetPath string) (backupPath string, err error) {
	if strings.TrimSpace(targetPath) == "" {
		return "", errors.New("selfupdate: 目标可执行文件路径为空")
	}
	if strings.TrimSpace(newPath) == "" {
		return "", errors.New("selfupdate: 新文件路径为空")
	}
	nf, err := os.Stat(newPath)
	if err != nil {
		return "", fmt.Errorf("selfupdate: 新文件不可用: %w", err)
	}
	if !nf.Mode().IsRegular() {
		return "", fmt.Errorf("selfupdate: 新文件不是常规文件: %s", newPath)
	}

	// 解析真实路径并保留原权限（至少带可执行位）。
	resolved := targetPath
	mode := os.FileMode(0o755)
	_, lerr := os.Lstat(targetPath)
	if lerr == nil {
		if r, rerr := filepath.EvalSymlinks(targetPath); rerr == nil && r != "" {
			resolved = r
		}
		if ti, serr := os.Stat(resolved); serr == nil {
			mode = ti.Mode().Perm() | 0o755
		} else if !os.IsNotExist(serr) {
			return "", fmt.Errorf("selfupdate: 无法检查目标文件: %w", serr)
		}
	} else if !os.IsNotExist(lerr) {
		return "", fmt.Errorf("selfupdate: 无法检查目标文件: %w", lerr)
	}

	// 备份现有目标（不存在则跳过）。
	backupPath = ""
	if ti, serr := os.Stat(resolved); serr == nil {
		if !ti.Mode().IsRegular() {
			return "", fmt.Errorf("selfupdate: 目标不是常规文件: %s", resolved)
		}
		backupPath = resolved + ".bak"
		if berr := copyFileAtomic(resolved, resolved+".bak.tmp", backupPath, mode); berr != nil {
			return "", fmt.Errorf("selfupdate: 备份当前文件失败: %w", berr)
		}
	}

	// 同目录暂存新文件，再原子替换。
	staged := resolved + ".new.tmp"
	if cerr := copyFileAtomic(newPath, staged, resolved, mode|0o755); cerr != nil {
		return "", fmt.Errorf("selfupdate: 替换目标文件失败: %w", cerr)
	}
	return backupPath, nil
}

// RollbackBinary 把 backupPath 原子地拷回 targetPath（同目录 .rollback.tmp → rename）。
func RollbackBinary(backupPath, targetPath string) error {
	if strings.TrimSpace(backupPath) == "" {
		return errors.New("selfupdate: 备份路径为空，无法回滚")
	}
	if strings.TrimSpace(targetPath) == "" {
		return errors.New("selfupdate: 目标可执行文件路径为空")
	}
	fi, err := os.Stat(backupPath)
	if err != nil {
		return fmt.Errorf("selfupdate: 备份文件不可用: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("selfupdate: 备份不是常规文件: %s", backupPath)
	}

	resolved := targetPath
	if r, rerr := filepath.EvalSymlinks(targetPath); rerr == nil && r != "" {
		resolved = r
	}
	if cerr := copyFileAtomic(backupPath, resolved+".rollback.tmp", resolved, 0o755); cerr != nil {
		return fmt.Errorf("selfupdate: 回滚失败: %w", cerr)
	}
	return nil
}

// copyFileAtomic 把 src 拷到 tmpPath，Chmod → Sync → Close 后 rename 到 dstPath。
// 失败时删除 tmpPath（若已创建），不触碰 dstPath。
func copyFileAtomic(src, tmpPath, dstPath string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	cleanup := func() {
		_ = out.Close()
		_ = os.Remove(tmpPath)
	}
	if _, err := io.Copy(out, in); err != nil {
		cleanup()
		return err
	}
	if err := out.Chmod(mode.Perm() | 0o755); err != nil {
		cleanup()
		return err
	}
	if err := out.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
