package selfupdate

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
)

// VerifyELF 检查 path 是否是 goarch 对应的 Linux ELF 可执行文件。
//
// 只读前 20 字节（e_ident 16 字节 + e_type 2 + e_machine 2），足够区分
// magic / 字节序 / 32-64 位 / 机器类型；任何不符都包裹 ErrBadELF 返回。
// 用途：Linux 自更新在替换自身之前，先确认下载物真是本架构的可执行文件，
// 避免把 HTML 错误页、gzip 包或别的架构的二进制换到线上。
func VerifyELF(path, goarch string) error {
	var wantClass byte
	var wantMachine uint16
	switch goarch {
	case "amd64":
		wantClass, wantMachine = 2, 0x003E
	case "arm64":
		wantClass, wantMachine = 2, 0x00B7
	case "386":
		wantClass, wantMachine = 1, 0x0003
	case "arm":
		wantClass, wantMachine = 1, 0x0028
	default:
		return fmt.Errorf("%w: 不支持的架构 %s", ErrBadELF, goarch)
	}

	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("%w: 无法读取 %s: %v", ErrBadELF, path, err)
	}
	defer f.Close()

	var hdr [20]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return fmt.Errorf("%w: 文件头不足 20 字节: %v", ErrBadELF, err)
	}

	if hdr[0] != 0x7f || hdr[1] != 'E' || hdr[2] != 'L' || hdr[3] != 'F' {
		return fmt.Errorf("%w: 缺少 ELF magic", ErrBadELF)
	}
	if hdr[5] != 1 { // EI_DATA：1 = little-endian
		return fmt.Errorf("%w: EI_DATA=%d，期望小端（1）", ErrBadELF, hdr[5])
	}
	if hdr[4] != wantClass { // EI_CLASS：1 = 32 位，2 = 64 位
		return fmt.Errorf("%w: EI_CLASS=%d，%s 期望 %d", ErrBadELF, hdr[4], goarch, wantClass)
	}
	// e_type 必须是 ET_EXEC(2) 或 ET_DYN(3, PIE 可执行文件)：
	// 排除 ET_NONE(0)/ET_REL(1, 目标文件)/ET_CORE(4) 等非可执行形态，
	// 避免把 .o、core dump 之类换到线上。
	if etype := binary.LittleEndian.Uint16(hdr[16:18]); etype != 2 && etype != 3 {
		return fmt.Errorf("%w: e_type=%d，期望 2（ET_EXEC）或 3（ET_DYN/PIE）", ErrBadELF, etype)
	}
	if machine := binary.LittleEndian.Uint16(hdr[18:20]); machine != wantMachine {
		return fmt.Errorf("%w: e_machine=0x%04X，%s 期望 0x%04X", ErrBadELF, machine, goarch, wantMachine)
	}
	return nil
}
